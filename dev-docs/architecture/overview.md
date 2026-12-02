# Architecture overview

libyaci is a dynamic gRPC client that uses server reflection to invoke methods
without generated protobuf stubs. It targets Cosmos SDK chains but works with any
reflection-enabled gRPC server. All current-chain capability comes from
reflection; unresolvable types fail with `TypeNotFoundError`.

## Components and ownership

| Area | Files | Responsibility |
|---|---|---|
| Client / connection | `client.go` | `Dial`, invocation entry points, context lifecycle, accessors |
| Resolver | `client.go` | Reflected descriptor cache, on-demand `Any` fetch, extensions |
| Reflection | `reflection.go` | Service listing, recursive descriptor fetch, registry build |
| Capability catalog | `catalog.go` | Advertised services/methods/messages and chain metadata |
| Endpoint health | `endpoint_health.go` | Escalating blacklists, rate-limit profiles, provider walls |
| Dynamic messages | `method.go`, `request.go`, `response.go` | Descriptor-backed request/response builders |
| Pagination | `pagination.go` | `Method.EachPage` over Cosmos `pagination.key`/`next_key` |
| Streaming | `stream.go` | Server-, client-, and bidirectional-streaming invocation |
| Cosmos helpers | `cosmos.go` | Convenience wrappers over reflected Cosmos query methods |
| Signing | `signing/` | `SIGN_MODE_DIRECT` transaction building, signing, broadcasting |
| ALPN workaround | `alpnfix/` | Disables grpc-go ALPN enforcement for older nodes |

## Connection and reflection flow

1. `Dial` parses options.
2. It creates a client-lifetime context independent of the dial context, then
   dials with `grpc.NewClient` (the connection is established lazily).
3. `fetchDescriptorSnapshot` lists advertised services and recursively fetches
   their file descriptors and dependencies. Reflection v1 is tried first, then
   v1alpha; the working version is cached per connection.
4. `buildFileDescriptorSetReport` topologically sorts the descriptors and
   registers them best-effort. Files that cannot be registered (unresolvable
   dependency or option) are skipped and returned; `Dial` surfaces them via
   `Client.SkippedFiles()` instead of failing the whole client.
5. The catalog is built from the registered files but only marks services
   actually advertised by `ListServices` as callable.

## Type resolution

`Resolver` implements `protoregistry.MessageTypeResolver` and
`ExtensionTypeResolver`. Resolution order for an unknown `Any` type:

1. primary reflected registry (cache hit, no network);
2. on-demand reflection fetch, coordinated by an `inProgress` singleflight map;
3. `TypeNotFoundError` with a diagnostic hint.

Extensions are not resolvable through `protoregistry.Files.FindDescriptorByName`,
so `FindExtensionByName` / `FindExtensionByNumber` walk file and message
extension declarations explicitly.

## Endpoint health

`EndpointHealth` (`endpoint_health.go`) is standalone and thread-safe; wire it
around a pool of endpoints. Semantics:

- Endpoint blacklist: 30s doubling per consecutive failure with no early
  cap — hours, days, up to a week (`maxBlacklist`); any success resets the
  counter.
- 429 / `RESOURCE_EXHAUSTED` never blacklist: the throttle structure is
  recorded as a `RateLimitInfo` profile (headers read verbatim) and the
  endpoint sleeps until the reported reset, capped at 60s.
- Provider walls: endpoints of one provider across networks share a wall key
  (last two domain labels; IPs stand alone). A wall error cools the whole
  wall briefly (5s→40s cap); a throttle cools it min(reset, 10s). `Pick`
  orders usable-first, so failover prefers a different provider while a wall
  cools.
- Health tracks transport availability only: app-level gRPC codes count as
  success (the endpoint answered).

Use `RecordHTTP`/`RecordGRPC` for outcome classification or `Record*` directly.

## Retry policy

Retries apply only to transient conditions:
`Unavailable`, `DeadlineExceeded`, `ResourceExhausted`, and `Aborted`.
Application errors (`InvalidArgument`, `NotFound`, `PermissionDenied`, local
parse errors) return immediately. Backoff is linear (2s, 4s, 6s…). Block-height
probing helpers pass a zero retry budget so an expected "height not available"
response is not retried. A timeout set with `WithDefaultTimeout` (or
`InvokeWithTimeout`) bounds the whole invocation, including retries and backoff.

## Thread safety

`Client` and `Resolver` are safe for concurrent use. The resolver guards its
registry with an `RWMutex`; concurrent lookups of the same symbol coordinate on
a per-symbol completion channel. Catalog maps are immutable after construction
and read under an `RWMutex`. Cache statistics use atomics. The reflection
version cache is a package-level map guarded by a mutex and cleared on
`Client.Close`.

## Compatibility and known limitations

- Go 1.24+, `grpc-go` v1.77, `protobuf` v1.36.
- Reflection v1 and v1alpha are both supported.
- TLS verifies against system roots by default; `WithTLSConfig` supplies a custom CA, client certificate, or `InsecureSkipVerify` for self-signed nodes.
- Some nodes fail ALPN negotiation; see the `alpnfix` package and the README.
- Streaming RPCs are supported: server-, client-, and bidirectional-streaming via
  `stream.go` (`ServerStream`/`ClientStream`/`BidiStream`).
- `applyDescriptorPatches` rewrites `cosmos.base.abci.v1beta1.TxResponse.raw_log`
  from string to bytes (cosmos-sdk#22414), so JSON output for that field is
  base64. Dynamic UTF-8 recovery patches other string fields on demand.
- `Dial` uses a lazy connection; `WithDialTimeout` bounds descriptor fetching,
  not the TCP dial.

## Related

- Human contract: [`../README.md`](../README.md)
- Agent project map: [`../AGENTS.md`](../AGENTS.md)
- Signing design: [`signing.md`](signing.md)
