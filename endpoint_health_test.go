package libyaci

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func testHealth() *EndpointHealth {
	h := NewEndpointHealth()
	now := time.Unix(1_000_000, 0)
	h.now = func() time.Time { return now }
	return h
}

func advance(h *EndpointHealth, d time.Duration) {
	base := h.now()
	h.now = func() time.Time { return base.Add(d) }
}

func TestEndpointHealthBlacklistEscalates(t *testing.T) {
	h := testHealth()

	h.RecordError("a:9090")
	h.RecordError("a:9090")
	// Two consecutive failures: 30s<<1 = 60s.
	if h.Usable("a:9090") {
		t.Fatal("endpoint must be blacklisted immediately after consecutive failures")
	}
	advance(h, 61*time.Second)
	if !h.Usable("a:9090") {
		t.Fatal("endpoint should have recovered after 60s")
	}

	h.RecordError("a:9090")
	h.RecordError("a:9090")
	h.RecordError("a:9090")
	// Three consecutive (fresh counter): 120s.
	h.RecordSuccess("a:9090")
	h.RecordError("a:9090")
	h.RecordError("a:9090")
	h.RecordError("a:9090")
	advance(h, 90*time.Second)
	if h.Usable("a:9090") {
		t.Fatal("endpoint should still be blacklisted at 90s into a 120s TTL")
	}
	advance(h, 31*time.Second)
	if !h.Usable("a:9090") {
		t.Fatal("endpoint should have recovered after the 120s TTL")
	}
}

func TestEndpointHealthSuccessResetsEscalation(t *testing.T) {
	h := testHealth()
	h.RecordError("a:9090")
	h.RecordError("a:9090")
	h.RecordSuccess("a:9090")
	h.RecordError("a:9090")
	// Escalation restarted: 30s, not 120s.
	advance(h, 31*time.Second)
	if !h.Usable("a:9090") {
		t.Fatal("success must reset the escalation counter")
	}
}

func TestEndpointHealthThrottleNeverBlacklists(t *testing.T) {
	h := testHealth()
	reset := h.now().Add(30 * time.Second)
	h.RecordRateLimit("a:9090", RateLimitInfo{
		Source:  "http-429",
		Limit:   "600",
		ResetAt: reset,
	})

	// Sleeping, not blacklisted: one success clears the throttle state.
	if h.Usable("a:9090") {
		t.Fatal("throttled endpoint should sleep until the window resets")
	}
	advance(h, 31*time.Second)
	if !h.Usable("a:9090") {
		t.Fatal("throttle sleep must end at the reported reset time")
	}

	// Profile is recorded for planning.
	info, ok := h.Profile("a:9090")
	if !ok || info.Limit != "600" {
		t.Fatalf("Profile = %+v, ok = %v; want limit 600", info, ok)
	}

	// A retry-after window is honored too, capped at 60s.
	h2 := testHealth()
	h2.RecordRateLimit("b:9090", RateLimitInfo{RetryAfter: 10 * time.Hour})
	if h2.Usable("b:9090") {
		t.Fatal("retry-after should put the endpoint to sleep")
	}
	advance(h2, maxThrottleSleep+time.Second)
	if !h2.Usable("b:9090") {
		t.Fatal("throttle sleeps must be capped")
	}
}

func TestEndpointHealthWallCoolsSiblings(t *testing.T) {
	h := testHealth()
	h.RecordError("cosmos-grpc.polkachu.com:14990")

	if h.Usable("osmosis-grpc.polkachu.com:12590") {
		t.Fatal("sibling endpoint on the same provider wall should be cooling")
	}
	if !h.Usable("grpc.zigchain.nodestake.org:443") {
		t.Fatal("a different provider must not be affected")
	}
	// Wall cooldown is strictly shorter than the endpoint blacklist.
	advance(h, 41*time.Second)
	if !h.Usable("osmosis-grpc.polkachu.com:12590") {
		t.Fatal("wall cooldown must expire faster than the endpoint blacklist")
	}
	if !h.Usable("cosmos-grpc.polkachu.com:14990") {
		t.Fatal("a single failure must not blacklist longer than 30s")
	}
}

func TestEndpointHealthPick(t *testing.T) {
	h := testHealth()
	h.RecordError("b:9090")
	got := h.Pick([]string{"a:9090", "b:9090", "c:9090"})
	want := []string{"a:9090", "c:9090", "b:9090"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Pick = %v, want %v", got, want)
	}
}

func TestEndpointHealthRecordHTTP(t *testing.T) {
	h := testHealth()
	header := http.Header{}
	header.Set("X-RateLimit-Limit", "600")
	header.Set("X-RateLimit-Remaining", "0")
	header.Set("Retry-After", "7")
	h.RecordHTTP("a:9090", 429, header)
	info, ok := h.Profile("a:9090")
	if !ok || info.Limit != "600" || info.Remaining != "0" || info.RetryAfter != 7*time.Second {
		t.Fatalf("RecordHTTP profile = %+v", info)
	}
	if h.Usable("a:9090") {
		t.Fatal("429 should sleep the endpoint")
	}

	// 5xx is a failure; 200 is a success.
	h.RecordHTTP("b:9090", 503, nil)
	if h.Usable("b:9090") {
		t.Fatal("503 should blacklist the endpoint")
	}
	h.RecordHTTP("c:9090", 200, nil)
	if !h.Usable("c:9090") {
		t.Fatal("200 should clear the endpoint")
	}
}

func TestEndpointHealthWallKey(t *testing.T) {
	cases := map[string]string{
		"cosmos-grpc.polkachu.com:14990": "polkachu.com",
		"10.70.48.107:9090":              "10.70.48.107",
		"localhost:9090":                 "localhost",
	}
	for endpoint, want := range cases {
		if got := wallKey(endpoint); got != want {
			t.Errorf("wallKey(%q) = %q, want %q", endpoint, got, want)
		}
	}
}

func TestEndpointHealthBlacklistKeepsEscalating(t *testing.T) {
	if got := blacklistTTL(1); got != 30*time.Second {
		t.Fatalf("blacklistTTL(1) = %v, want 30s", got)
	}
	if got := blacklistTTL(5); got != 480*time.Second {
		t.Fatalf("blacklistTTL(5) = %v, want 480s", got)
	}
	// 15 consecutive failures ≈ 5.7 days, past the old 480s cap.
	if got := blacklistTTL(15); got != 136*time.Hour+32*time.Minute {
		t.Fatalf("blacklistTTL(15) = %v, want ~5.7d", got)
	}
	// Escalation bottoms out at a week, never more.
	if got := blacklistTTL(50); got != maxBlacklist {
		t.Fatalf("blacklistTTL(50) = %v, want one week", got)
	}
	if got := blacklistTTL(1000); got != maxBlacklist {
		t.Fatalf("blacklistTTL(1000) = %v, want one week", got)
	}
}
