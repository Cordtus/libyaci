package libyaci

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RateLimitInfo positively identifies the rate-limit structure of an
// endpoint, as reported by that endpoint (HTTP headers or gRPC metadata).
// It is recorded verbatim so callers can plan request budgets per endpoint.
type RateLimitInfo struct {
	// Source names where the signal came from: "http-429", "grpc-resource-exhausted".
	Source string
	// Limit is the raw X-RateLimit-Limit value (budget per window).
	Limit string
	// Remaining is the raw X-RateLimit-Remaining value.
	Remaining string
	// ResetAt is the absolute window reset time when the endpoint reports one.
	ResetAt time.Time
	// RetryAfter is a relative delay, from Retry-After or gRPC metadata.
	RetryAfter time.Duration
}

// endpointState tracks one endpoint's health.
type endpointState struct {
	failures     int       // consecutive non-throttle failures
	blockedUntil time.Time // zero = usable
	throttled    bool      // blocked by a rate limit rather than a failure
}

// wallState tracks a provider's shared rate-limit wall.
type wallState struct {
	hits          int
	cooldownUntil time.Time
}

// EndpointHealth tracks endpoint reliability across a set of endpoints so a
// caller can fail over quickly and stop paying for endpoints that keep
// failing.
//
// Three rules:
//
//  1. A failing endpoint (timeouts, 5xx, connection errors) is blacklisted
//     with a TTL that doubles per consecutive failure (30s to a cap). Any
//     success resets the counter.
//  2. Rate-limit responses (429 / RESOURCE_EXHAUSTED) are NOT failures:
//     they are information. The endpoint's throttle structure is recorded
//     as a RateLimitInfo profile and the endpoint sleeps only until the
//     window resets (capped).
//  3. Endpoints from the same provider across networks (grpc/rpc/LCD on
//     osmosis/cosmos/...) are often the same node behind one rate-limit
//     wall. A provider-level "wall" cooldown - always shorter than the
//     endpoint penalty - lets Pick prefer a different provider while the
//     wall cools.
//
// EndpointHealth is safe for concurrent use.
type EndpointHealth struct {
	mu        sync.Mutex
	endpoints map[string]*endpointState
	walls     map[string]*wallState
	profiles  map[string]RateLimitInfo

	// now is injectable for deterministic tests.
	now func() time.Time
}

// NewEndpointHealth returns a ready-to-use tracker.
func NewEndpointHealth() *EndpointHealth {
	return &EndpointHealth{
		endpoints: make(map[string]*endpointState),
		walls:     make(map[string]*wallState),
		profiles:  make(map[string]RateLimitInfo),
		now:       time.Now,
	}
}

// blacklistTTL doubles per consecutive failure: 30s, 60s, 120s, ... with no
// upper bound on escalation except maxBlacklist: endpoints that keep
// failing end up blacklisted for hours, days, up to a week.
func blacklistTTL(failures int) time.Duration {
	shift := failures - 1
	if shift < 0 {
		shift = 0
	}
	ttl := 30 * time.Second << uint(shift)
	if ttl > maxBlacklist || ttl <= 0 { // <=0 also guards overflow
		ttl = maxBlacklist
	}
	return ttl
}

// maxBlacklist is the ceiling for escalating blacklists: a week.
const maxBlacklist = 7 * 24 * time.Hour

// wallErrorTTL cools a provider's wall after one of its endpoints fails:
// 5s, 10s, 20s, capped at 40s. Short by design: sibling endpoints MAY be
// the same node, but the penalty must never grow to blacklist scale.
func wallErrorTTL(hits int) time.Duration {
	shift := hits - 1
	if shift > 3 {
		shift = 3
	}
	if shift < 0 {
		shift = 0
	}
	return 5 * time.Second << uint(shift)
}

// maxThrottleSleep caps rate-limit sleeps; blacklists have no such cap.
const maxThrottleSleep = 60 * time.Second

// throttleSleep computes how long to avoid a throttled endpoint.
func throttleSleep(info RateLimitInfo, now time.Time) time.Duration {
	var sleep time.Duration
	switch {
	case !info.ResetAt.IsZero() && info.ResetAt.After(now):
		sleep = info.ResetAt.Sub(now)
	case info.RetryAfter > 0:
		sleep = info.RetryAfter
	default:
		sleep = 10 * time.Second
	}
	if sleep > maxThrottleSleep {
		sleep = maxThrottleSleep
	}
	return sleep
}

// wallKey reduces an endpoint to its provider domain: all
// <provider>.polkachu.com hosts share "polkachu.com"; IP endpoints stand alone.
func wallKey(endpoint string) string {
	host := endpoint
	if i := strings.LastIndex(endpoint, ":"); i >= 0 {
		host = endpoint[:i]
	}
	host = strings.Trim(host, "[]")
	labels := strings.Split(host, ".")
	if len(labels) >= 2 && net.ParseIP(host) == nil {
		return labels[len(labels)-2] + "." + labels[len(labels)-1]
	}
	return host
}

// RecordSuccess clears any failure count and blacklist for the endpoint and
// cools the provider wall.
func (h *EndpointHealth) RecordSuccess(endpoint string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.endpoints, endpoint)
	delete(h.walls, wallKey(endpoint))
}

// RecordError blacklists a failed endpoint with an escalating TTL and puts
// the provider wall on a short cooldown.
func (h *EndpointHealth) RecordError(endpoint string) {
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()

	state := h.endpoints[endpoint]
	if state == nil {
		state = &endpointState{}
		h.endpoints[endpoint] = state
	}
	state.failures++
	state.blockedUntil = now.Add(blacklistTTL(state.failures))
	state.throttled = false

	wall := h.walls[wallKey(endpoint)]
	if wall == nil {
		wall = &wallState{}
		h.walls[wallKey(endpoint)] = wall
	}
	wall.hits++
	wall.cooldownUntil = now.Add(wallErrorTTL(wall.hits))
}

// RecordRateLimit handles a 429/RESOURCE_EXHAUSTED response: the endpoint
// works, its budget is spent. It sleeps until the window resets (capped),
// does NOT escalate the blacklist, and the throttle structure is recorded
// as a profile for planning.
func (h *EndpointHealth) RecordRateLimit(endpoint string, info RateLimitInfo) {
	now := h.now()
	sleep := throttleSleep(info, now)
	h.mu.Lock()
	defer h.mu.Unlock()

	state := h.endpoints[endpoint]
	if state == nil {
		state = &endpointState{}
		h.endpoints[endpoint] = state
	}
	state.blockedUntil = now.Add(sleep)
	state.throttled = true

	wall := h.walls[wallKey(endpoint)]
	if wall == nil {
		wall = &wallState{}
		h.walls[wallKey(endpoint)] = wall
	}
	wallSleep := sleep
	if wallSleep > 10*time.Second {
		wallSleep = 10 * time.Second
	}
	if remaining := time.Until(wall.cooldownUntil); wall.cooldownUntil.IsZero() || wallSleep > remaining {
		wall.cooldownUntil = now.Add(wallSleep)
	}
	h.profiles[endpoint] = info
}

// Profile returns the last recorded throttle structure for an endpoint.
func (h *EndpointHealth) Profile(endpoint string) (RateLimitInfo, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	info, ok := h.profiles[endpoint]
	return info, ok
}

// Usable reports whether the endpoint is currently worth calling: not
// blacklisted/throttled AND its provider wall not cooling.
func (h *EndpointHealth) Usable(endpoint string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if state, ok := h.endpoints[endpoint]; ok {
		if !state.blockedUntil.IsZero() && h.now().Before(state.blockedUntil) {
			return false
		}
	}
	if wall, ok := h.walls[wallKey(endpoint)]; ok {
		if !wall.cooldownUntil.IsZero() && h.now().Before(wall.cooldownUntil) {
			return false
		}
	}
	return true
}

// Pick orders endpoints for failover: usable endpoints first in the given
// order (so a caller's priority ordering is preserved), known-bad endpoints
// last as a last resort. The list is never emptied: even a blacklisted
// endpoint is returned rather than dropping it entirely.
func (h *EndpointHealth) Pick(endpoints []string) []string {
	good := make([]string, 0, len(endpoints))
	bad := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if h.Usable(endpoint) {
			good = append(good, endpoint)
		} else {
			bad = append(bad, endpoint)
		}
	}
	return append(good, bad...)
}

// RecordHTTP classifies one HTTP call outcome by status code and response
// headers: 429 becomes a rate limit (positively identified from
// X-RateLimit-* / Retry-After), 5xx and transport-ish errors become
// failures, anything else a success.
func (h *EndpointHealth) RecordHTTP(endpoint string, statusCode int, header http.Header) {
	switch {
	case statusCode == http.StatusTooManyRequests:
		h.RecordRateLimit(endpoint, rateLimitFromHeaders(header))
	case statusCode >= 500:
		h.RecordError(endpoint)
	default:
		h.RecordSuccess(endpoint)
	}
}

// rateLimitFromHeaders reads the standard rate-limit headers verbatim.
func rateLimitFromHeaders(header http.Header) RateLimitInfo {
	info := RateLimitInfo{Source: "http-429"}
	if v := header.Get("X-RateLimit-Limit"); v != "" {
		info.Limit = v
	}
	if v := header.Get("X-RateLimit-Remaining"); v != "" {
		info.Remaining = v
	}
	if v := header.Get("X-RateLimit-Reset"); v != "" {
		var epoch int64
		if _, err := fmt.Sscanf(v, "%d", &epoch); err == nil && epoch > 0 {
			info.ResetAt = time.Unix(epoch, 0)
		}
	}
	if v := header.Get("Retry-After"); v != "" {
		var seconds int
		if _, err := fmt.Sscanf(v, "%d", &seconds); err == nil && seconds >= 0 {
			info.RetryAfter = time.Duration(seconds) * time.Second
		}
	}
	return info
}

// RecordGRPC classifies one gRPC call outcome. Health tracks TRANSPORT
// availability, not application semantics: a node that answers with a
// chain-level rejection ("insufficient funds") is a working endpoint.
// Only transport-flavored statuses blacklist, and RESOURCE_EXHAUSTED /
// 429 markers are treated as rate limits, not failures.
func (h *EndpointHealth) RecordGRPC(endpoint string, err error) {
	if err == nil {
		h.RecordSuccess(endpoint)
		return
	}
	grpcStatus, ok := status.FromError(err)
	if !ok {
		// Not a gRPC status (connection error, context deadline).
		h.RecordError(endpoint)
		return
	}
	switch grpcStatus.Code() {
	case codes.ResourceExhausted:
		h.RecordRateLimit(endpoint, RateLimitInfo{
			Source:     "grpc-resource-exhausted",
			ResetAt:    time.Time{},
			RetryAfter: 10 * time.Second,
		})
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		h.RecordError(endpoint)
	default:
		// The endpoint answered; the error is chain/app-level.
		h.RecordSuccess(endpoint)
	}
}
