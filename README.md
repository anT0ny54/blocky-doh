# Blocky + DoH gateway for SnapDeploy

**Version 1.0.2** — release notes in [`CHANGELOG.md`](CHANGELOG.md). The gateway reports this version in its startup log and sends the matching `hagezi-doh/<version>` value as its backend `User-Agent`.

Minimal public DNS-over-HTTPS service using:

- Alpine Linux 3.25 runtime
- Go 1.27.5 build toolchain (the module itself declares Go 1.27)
- Blocky v0.38.0
- HaGeZi DoH upstreams
- DNS-only Go HTTP gateway for the exact **99 requests / 60 seconds / client IP** rule
- Public listener on `$PORT` (local default: `8080`)
- Blocky listens on loopback only: HTTP on `127.0.0.1:8053` (the gateway's backend) and DNS on `127.0.0.1:5353` (unused by the gateway, pinned to loopback so Blocky does not bind its default `:53`); no TLS/HTTPS listener

## Architecture

```text
Internet / SnapDeploy HTTPS
          |
          v
  doh-gateway :$PORT
     |       |
     |       +-- per-client-IP limiter (IPv4 exact, IPv6 grouped by prefix): 99 / 60s strict sliding window
     |       +-- per-client-identity health budget on /healthz (HEALTH_RATE, default 60 / 60s; IPv6 grouped by prefix)
     |       +-- max concurrent DNS requests: 8 (default and hard cap; configurable only downward)
     |       +-- DNS wire-format validation
     |
     v
 Blocky 0.38.0
 127.0.0.1:8053
     |
     +-- HTTPS to HaGeZi DoH upstreams
```

The exact **99 requests / 60 seconds / client IP** policy is deliberately kept in the gateway rather than delegated to Blocky, so the policy remains independent of Blocky release changes.

The limiter is a **strict sliding window**: at most 99 requests per client identity fall inside any rolling 60-second span. Client identity is the exact IPv4 address, or the IPv6 address masked to `IPV6_PREFIX` (default `/64`, see Configuration) so address rotation inside one routed prefix cannot mint additional windows. There is no token refill — after a full 99-request burst, further requests are admitted only as earlier timestamps age out of the window. Two rejection modes are distinguished: an over-budget client receives `429` with a `Retry-After` header holding the whole seconds until its oldest request leaves the window (at most 60), while a new client arriving when the fixed client table is full receives `503`, so capacity exhaustion is not mistaken for per-client throttling.

Client states whose newest accepted request is more than 2 minutes old — or older than the window, if the window is longer than that — are evicted by a 60-second background sweep and, when the table is full, by an on-demand scan that runs at most once per second. Because the idle threshold is never shorter than the window, a state is never evicted while it still holds live timestamps, so eviction cannot reset a client's budget; live states are also never evicted to admit a new client. Liveness is derived from the newest stored timestamp, so a state becomes eligible for eviction after an idle period of `max(2 minutes, window)`; the next 60-second sweep or capacity scan reclaims it. No separate liveness field is tracked.

The limiter is process-local: client tables remain in gateway memory, and each accepted request is stored as a compact `int64` elapsed timestamp measured from the process's monotonic clock origin. Nothing is persisted or shared across replicas. A process restart starts fresh rate-limit tables and budgets; multiple replicas enforce independent budgets. Deployments requiring durable or fleet-wide quotas must enforce them at a shared edge.

The rate budget is charged only after a request passes body validation and the concurrency gate, so malformed or over-capacity requests never consume a client's window. Client identities are normalized after parsing (IPv6 zone removed, IPv4-mapped addresses unmapped, canonical text form), so alternate textual encodings of the same address cannot occupy multiple limiter states. Parsing and prefix masking use `net/netip`, and the prefix mask is applied on top of that normalization, preserving the existing string-key format. Proxy identity headers are honored only from loopback peers or peers in `TRUSTED_PROXIES` (see below). A client that connects directly to a `TRUST_PROXY=true` gateway therefore cannot forge an identity through proxy headers, provided its TCP peer address is outside the trusted networks (see the client-IP section for the caveat that applies to Docker-published ports). Whether the headers a trusted edge forwards can be trusted depends on that edge, as described in the client-IP section below.

The limiter samples each request timestamp after acquiring the client-state lock, keeping concurrent requests for one IP ordered with their window updates. The `Retry-After` delay is calculated from that elapsed timestamp and the oldest in-window timestamp snapshot before the lock is released; later requests cannot change a rejection's delay, and the value is capped at the configured window as a defensive bound. Timestamps remain ordered, so expired entries are skipped with a binary search and the oldest request is available in O(1).

The `/dns-query` path is implemented by `doh-gateway`, which answers bodyless `OPTIONS` preflights (`204`) with a fixed CORS policy (`GET`, `POST`, `OPTIONS`; request headers `accept` and `content-type`) and a 10-minute `Access-Control-Max-Age`. Every `/dns-query` response, including gateway-generated errors, carries `Access-Control-Allow-Origin: *`; `Retry-After` is exposed so browser clients can read the rate-limit delay. Credentialed CORS is not enabled. A valid, bodyless `OPTIONS` preflight returns before DNS concurrency slots and the DoH rate limiter, so preflights do not consume the 99-request DNS quota. Methods other than `GET`, `POST` and `OPTIONS` receive `405`. Blocky v0.38.0 supports DoH itself, but this project intentionally keeps every Blocky listener on loopback and serves `/dns-query` through the resource-bounded gateway instead. Blocky's loopback HTTP listener also exposes its REST API; the gateway never proxies it, because it only forwards DNS messages to `/dns-query`. The `pprof.enable: false` setting in `config.yml` disables Blocky's `/debug` profiler endpoints at the resolver itself. Neither the REST API nor the profiler is exposed through the public gateway.

The Blocky dependency intentionally remains pinned to `v0.38.0` for this maintenance set. Upstream has since published [`v0.39.0`](https://github.com/0xERR0R/blocky/releases), on 2026-12-23; this project does not adopt that newer application release here, so the validated Blocky build/configuration baseline stays unchanged. The `v0.38.0` minimum is still important: upstream [GHSA-x89x-9x44-rqv9](https://github.com/0xERR0R/blocky/security/advisories/GHSA-x89x-9x44-rqv9) identifies versions through `v0.37.0` as affected by untrusted HTTP forwarding-header identity spoofing and lists `v0.38.0` as patched. The gateway creates a fresh loopback backend request and forwards only its DNS message and gateway-owned headers; it does not relay client-supplied forwarding headers to Blocky. Do not lower this dependency pin below `v0.38.0`.

## SnapDeploy deployment

1. Upload/connect this repository with the Dockerfile.
2. Use the Small container size (512 MB / 0.25 vCPU). For an always-available public resolver, attach Always-On; free containers sleep after about 15 minutes without traffic, and automated clients do not wake them.
3. Do **not** create a `PORT` environment variable manually; SnapDeploy manages it. The image advertises port `8080`, so SnapDeploy can detect the service port.
4. No database, Redis, RabbitMQ, or other SnapDeploy add-on is required. Blocky's DNS response cache is in-memory and Blocky is otherwise stateless.
5. Add a custom domain for public DoH clients when needed. SnapDeploy currently makes custom domains available only on Always-On containers; its edge terminates HTTPS and routes to the container. Without a custom domain, the shared `containers.snapdeploy.app` hostname has a documented platform cap of 100 requests per minute per source IP per app ([SnapDeploy limits](https://snapdeploy.dev/docs/free-tier)). The gateway's strict 99-per-60-second DoH quota is a separate endpoint-level budget. Externally routed requests to other paths, including `/healthz`, still count against the platform cap; the Docker `HEALTHCHECK` itself probes `127.0.0.1:$PORT` from inside the container and does not traverse the SnapDeploy edge.
6. Use `/dns-query` as the DoH path.

The Docker build uses a single Go builder stage (the Small tier's two-stage limit leaves exactly one builder plus one runtime stage): it installs `coreutils`, `git` and `make`, then clones and builds Blocky. `coreutils` supplies GNU `date`, which the pinned Blocky Makefile needs for `date --iso-8601=seconds` and its `date -d` linker timestamp; Alpine's BusyBox `date` does not support the GNU long option. The builder then copies in the gateway sources, runs `go vet` and `go test`, and builds the gateway binary with `-trimpath` and `-ldflags="-s -w"` to remove build-path and symbol/debug metadata, matching the local build command below. Before the runtime image is assembled, it runs Blocky's own `validate` command against the exact packaged `/out/config.yml`, then runs `sh -n` against the packaged `entrypoint.sh`. Blocky's validator checks its own configuration schema and loading rules; the separate `entrypoint.sh` guard enforces this deployment's fixed loopback listeners and gateway/backend contract again at container startup. These checks are complementary: a config can be valid Blocky YAML but still be incompatible with this gateway's required listener layout. Because the Blocky clone/build precedes the gateway `COPY` instructions, editing gateway sources leaves the cached Blocky layers untouched; only the later layers rebuild. That stage clones the Blocky repository at the pinned `BLOCKY_VERSION` tag (`v0.38.0`, overridable with `--build-arg BLOCKY_VERSION=<tag>`) and builds it with `make build BIN_OUT_DIR=/bin`. The build requires network access to github.com for the clone step, so restricted build environments without outbound HTTPS to GitHub fail there with a `Failed to connect to github.com port 443`-style error.

Runtime file permissions (`0555` for binaries and `entrypoint.sh`, `0444` for `config.yml`) are set in the builder stage and carried over by `COPY --from`, so the runtime stage has no `chmod` layer that would store a second copy of the Blocky binary.

The runtime application payload is limited to the gateway binary, the Blocky binary, `config.yml`, and `entrypoint.sh`; the Alpine base supplies BusyBox (including the `wget` applet used by the health check) and the image adds `ca-certificates`. The service runs as the unprivileged `app` user — **without `CAP_NET_BIND_SERVICE`**.

`entrypoint.sh` validates the listener contract before starting either process:

- `ports.dns` must be exactly one scalar `127.0.0.1:5353`. Blocky defaults this listener to privileged port `53`, so omission, an empty value, a wildcard bind, or a list is rejected.
- `ports.http` must be exactly one scalar `127.0.0.1:8053`, matching the gateway's fixed backend address. Nested, duplicate, missing, list-valued, malformed, or mismatched settings fail closed.
- Any `ports.tls` or `ports.https` setting is rejected, including disabled or empty placeholders; the gateway provides the only public HTTP listener. `ports.dohPath` may be omitted (Blocky's default is `/dns-query`) or set explicitly to `/dns-query`. `ports.proxyProtocol` and unknown `ports` keys are rejected because the gateway does not send a PROXY protocol preamble and the guard cannot safely validate unknown listener settings. `ports.freeBind` remains available as a direct `true`/`false` boolean scalar.
- The small YAML guard recognizes plain and quoted top-level `ports` and listener keys, scalar/flow-list/block-list syntax, and trailing comments so it can fail closed on hidden or conflicting listener settings. Both required listeners must resolve to exactly one scalar value; appended list items and malformed scalar continuations are rejected. The optional `freeBind` setting is accepted only as a direct, unquoted lowercase `true` or `false` boolean; quoted values are YAML strings and are rejected. This deliberately follows Blocky's typed boolean field rather than treating a quoted string as an equivalent value. At the top level it also rejects explicit, tagged, anchored, aliased, escaped double-quoted key forms, and YAML merge keys, because those can introduce alternate or duplicate mappings that this line-oriented guard cannot safely resolve without applying YAML merge rules. A leading UTF-8 byte-order mark and CRLF line endings are accepted, matching Blocky's YAML parser; a file whose only line breaks are bare CR characters (no LF) is refused, because the line-oriented guard reads it as a single line and fails closed rather than validating it; tab indentation inside the `ports` block is rejected because YAML does not allow it. Anywhere in the file it rejects YAML document markers (`---`/`...`) and directives (`%YAML`/`%TAG`). Within the listener configuration it also rejects aliases, merge keys, tags, block scalars, multiline quoted listener values, inline `ports` mappings, duplicate `ports` mappings, duplicate listener keys, duplicate `freeBind` keys, a `freeBind` value that is not a boolean scalar, and unsupported syntax rather than guessing at Blocky's merged effective configuration. Blocky can merge document-separated mappings, so the guard requires one uncomplicated YAML document that it can validate completely.
- `PORT` must be one fixed numeric TCP port from `1024` through `65535` (an optional leading `:` and surrounding ASCII whitespace are accepted; the entrypoint forces `LC_ALL=C` for this check, so Unicode spaces such as U+00A0 are refused even though Go's `strings.TrimSpace` would strip them). Leading zeroes are accepted before a non-zero digit and do not change the decimal port (even with a long zero prefix); the prefix is removed in one shell expansion. A value made only of zeroes is still port `0` and is rejected. An unset or whitespace-only `PORT` selects `8080`; a bare `:`, privileged ports, out-of-range numbers, and malformed values are rejected. This avoids binding an ephemeral port that the container health check cannot discover.

The guard's awk runs under `LC_ALL=C`, so its byte-level checks (including the UTF-8 byte-order-mark match) behave the same whatever locale the host uses. A UTF-8 locale in gawk would make `sprintf("%c", ...)` emit multi-byte characters, so a BOM-prefixed configuration would be wrongly rejected.

The image health check (every 30 s, 3 s timeout, 5 s start period, 3 retries) requests `/healthz` on `$PORT` (default `8080`).

Example endpoint after a custom domain is attached:

`https://dns.example.com/dns-query`

The `/healthz` endpoint (`GET`/`HEAD`) returns `200` only when a TCP connection to Blocky's loopback listener (`127.0.0.1:8053`) succeeds within 250 ms, otherwise `503`. This lets the container health check catch a failed DNS backend rather than reporting the gateway as ready by itself. It is a connect check only, not a DNS query. `/healthz` is public, so it carries its own coarse per-client-identity budget (`HEALTH_RATE`, default 60 requests per 60-second window, independent of `RATE_LIMIT`; IPv6 clients are grouped by `IPV6_PREFIX`); an over-budget client receives `429` with `Retry-After`. If the health limiter's client table is full and a new identity cannot be admitted, it returns `503` rather than misreporting capacity exhaustion as a per-client rate limit. Methods other than `GET`/`HEAD` receive `405`; a body indicated by HTTP request framing on either accepted method receives `400` before the health budget is charged or the backend probe runs, and without reading the payload. Other paths are intentionally rejected with `404`; the one exception is a non-canonical path such as `//dns-query` or `/a/../dns-query`, which Go's `http.ServeMux` answers with a `301 Moved Permanently` redirect to the cleaned path before routing (covered by `TestNonCanonicalDoHPathRedirects`, which accepts 301 or 307).

## DoH handling and validation

The gateway accepts RFC-style DoH GET and POST requests on `/dns-query`:

- GET `dns=` values are decoded as canonical, unpadded base64url and forwarded internally as bounded POST requests. GET requests must be bodyless: a request body indicated by HTTP framing (including declared-length and unknown-length/chunked bodies) is rejected with `400` instead of being silently ignored. Padding, characters outside the base64url alphabet, embedded CR/LF, non-canonical trailing bits, malformed query escapes, and duplicate `dns` parameters are also rejected with `400`. A repeated `dns` parameter is treated as invalid even when one copy is empty (`dns=&dns=<query>`), because the request is ambiguous; a single empty `dns=` is reported as missing.
- GET query strings longer than `dns=` plus the base64url-encoded form of 8,192 bytes (10,923 encoded characters; 10,927 characters including `dns=`) are rejected with `413` before the query string is parsed at all. This single bound also caps the `dns=` value, so no decoded message can exceed 8,192 bytes. `HEAD` and any method other than `GET`/`POST`/`OPTIONS` receives `405`.
- POST requests require `application/dns-message` and are capped at 8,192 bytes (the gateway's wire-format cap, well under the 65,535-byte DNS maximum). A declared `Content-Length` over the cap is rejected before reading the body; streaming bodies are bounded while being read.
- Incoming DNS messages are structurally validated before Blocky is called; exactly one DNS question is required and resource records are capped at 743, the maximum uncompressed count that can fit in an 8,192-byte message.
- Upstream responses must be HTTP `200`, use `application/dns-message` and not declare a body over the size bound (all checked before the body is read, so error bodies are never buffered), fit the same size bound while reading, and match any non-negative declared `Content-Length` exactly. Clean EOF is accepted for unknown-length bodies; malformed or truncated HTTP body framing (including chunked-transfer truncation) is rejected even when the received bytes happen to form a structurally valid DNS message. Responses must also have valid DNS wire structure, preserve the request transaction ID, opcode and recursion-desired bit, and echo the request's question section (owner name and QTYPE/QCLASS, compression-expanded with label boundaries preserved).
- Backend response headers are capped at 16 KiB, response bodies at 8,192 bytes, and backend redirects are never followed.
- The gateway never forwards arbitrary upstream response headers to clients.

This validation is primarily a resource-safety and protocol-correctness guard; it does not replace DNSSEC validation or Blocky's resolver protections.

### Request order and status codes

For `/dns-query`, unsupported methods receive `405`; a bodyless `OPTIONS` preflight is answered immediately with `204` before either the concurrency gate or the DNS rate limiter (an `OPTIONS` request with a body receives `400` at that same early stage). A `GET` with a framed body receives `400` after it acquires a concurrency slot but before query decoding, client-identity resolution, or rate accounting; the gateway rejects it from framing metadata without reading the payload. Body detection covers declared and unknown-length/chunked HTTP/1.1 requests and HTTP/2 streams. `GET` and `POST` requests are otherwise checked in this order, and the first failing check decides the response: concurrency gate, body/query decoding and size, DNS wire-format validation, client-identity resolution (a non-loopback trusted proxy without a valid identity is rejected with `503` in strict mode), per-client rate limiter, and finally the backend call. The concurrency gate is intentionally before parsing so malformed or oversized request floods cannot consume unbounded CPU or memory outside the configured in-flight budget. The gate slot is released as soon as the upstream answer has been verified, before the response is written to the client, so a slow-reading client cannot hold one of the few slots while its reply drains. The rate budget is charged only after DNS validation, so malformed requests do not consume a client window; preflights and rejected GET bodies do not consume that DNS budget either.

| Status | When |
|---|---|
| `200` | Valid, fully verified DNS response from Blocky (`application/dns-message`, explicit `Content-Length`, `Cache-Control: no-store`, `Access-Control-Allow-Origin: *`). |
| `204` | `OPTIONS` preflight on `/dns-query`. |
| `400` | GET without `dns=`, a body on GET or OPTIONS, duplicate `dns` parameters or malformed query escapes, padded or otherwise invalid base64url, unreadable POST body, or a message that fails DNS structural validation. |
| `405` | Method not allowed (`Allow` header is set). |
| `413` | GET raw query string over the 10,927-character bound, or POST body over 8,192 bytes. |
| `415` | POST whose `Content-Type` is not `application/dns-message` (parameters such as `charset` are accepted). |
| `429` | Client exceeded its sliding window (or its `/healthz` budget); `Retry-After` is 1–60 seconds. |
| `500` | The gateway could not build the backend request. |
| `502` | An upstream failure that is neither a deadline nor a client cancellation (for example, connection refused), or a response that failed any verification check (status, content type, HTTP body framing or declared/body size consistency, wire format, transaction ID, opcode/RD echo, or question echo). |
| `503` | Concurrency limit reached, the client table is full and the client is new, or a non-loopback trusted proxy presented no valid client identity (strict mode, on either endpoint). Also `/healthz` when Blocky's listener is unavailable or its client table is full for a new identity. |
| `504` | A deadline was reached in the backend exchange: the gateway's 3-second request deadline (including any other failure that surfaces after it has expired), the 2.5-second response-header timeout, or a response-body read timeout. |

All gateway-generated error responses are plain text with `Cache-Control: no-store`. Errors from `/dns-query` carry the same wildcard `Access-Control-Allow-Origin` policy as successful replies, and expose `Retry-After` to browser clients; `/healthz` and unmatched-path errors do not add CORS headers.

## Important client-IP setting

`TRUST_PROXY=true` is enabled in the production image for the intended SnapDeploy edge deployment. The gateway consults proxy identity headers only when the TCP peer is loopback or belongs to a `TRUSTED_PROXIES` network; headers from every other peer are ignored and the TCP peer address is used, so `TRUST_PROXY` cannot be abused by a client that reaches the gateway from a public address. That guarantee depends on the TCP source address the gateway sees. If the port is published through Docker's userland proxy, or any NAT rewrites the source to a private address such as the bridge gateway (`172.17.0.1`), that peer falls inside the default RFC 1918 trust list and its `X-Forwarded-For` is honored. For a directly published port, run with `TRUST_PROXY=false` (as the local test and `docker-compose.yml` do) or set `TRUSTED_PROXIES` to the real edge addresses. When `TRUST_PROXY=true` and `TRUSTED_PROXIES` is unset, the gateway trusts link-local, IPv6 ULA and the RFC 1918 private ranges — the non-loopback networks a platform load balancer typically connects from. Loopback peers are trusted separately, independent of this CIDR list. Set `TRUSTED_PROXIES` to an explicit comma-separated list of IPs/CIDRs to restrict trust further (bare IPs match exactly; invalid entries are ignored). An explicitly empty list or a list with no valid entries trusts no non-loopback proxy networks; it does not fall back to the broad defaults. When `TRUST_PROXY=false`, no headers are ever trusted. In that mode `TRUST_SECRET` and `TRUSTED_PROXIES` have no effect, and the gateway logs a startup warning when `TRUST_SECRET` is non-empty or `TRUSTED_PROXIES` is set (including an explicitly empty value).

Forwarded identity values are parsed as IP literals. One balanced pair of square brackets is accepted for an address; unmatched or nested brackets are ignored rather than stripped into a different value.

On top of peer trust, two mechanisms close the remaining identity gaps:

- **Signed identity (spoofing-proof):** set `TRUST_SECRET` to a shared secret and have the edge send the client IP in the `TRUST_HEADER` header (default `X-Real-Client-IP`) together with a lowercase hex HMAC-SHA256 of the exact header value in `<TRUST_HEADER>-Sig` (default `X-Real-Client-IP-Sig`). `TRUST_SECRET` is opaque key material and is used exactly as supplied, including any leading or trailing whitespace. The gateway accepts the identity only when the signature verifies, so a client cannot forge an identity even if a header value reaches the gateway un-sanitized. Without `TRUST_SECRET`, the gateway falls back to the conventional headers (`CF-Connecting-IP`, first valid `X-Forwarded-For`, `X-Real-IP`), which the edge must still sanitize. The fallback takes the first valid `X-Forwarded-For` address (normally the left-most entry; malformed entries are skipped), which is only trustworthy when the trusted edge overwrites that header. An edge that *appends* to a client-supplied `X-Forwarded-For` lets each client choose its own identity and so bypass `RATE_LIMIT`; in that case set `TRUST_SECRET`. The rule that trusted-peer headers are ignored from untrusted peers still holds regardless of the edge's behavior.
- **Strict identity (no silent proxy bucket):** with `TRUST_REQUIRE_IDENTITY=true` (the default), a non-loopback trusted peer that presents no valid identity receives `503` instead of being attributed to the proxy itself. Loopback peers are implicitly trusted and exempt from the strict identity requirement, so the container health check works without identity headers. Set it to `false` only if your platform sometimes forwards requests without any client-identity header.

Rate identity is prefix-based: an actor controlling multiple routed IPv6 prefixes could still obtain multiple windows. That is a threat-model boundary for an anonymous public resolver — the per-prefix sliding window plus the bounded client table are the enforcement mechanism, and a shorter prefix (for example `/48`) can be selected with `IPV6_PREFIX`, at the cost of grouping more users into one identity.

For a direct local or container test, set `TRUST_PROXY=false`. The Dockerfile's `ENV` defaults to `true` for the SnapDeploy load balancer.

## Shutdown behavior

On `SIGINT`, `SIGTERM`, `SIGHUP` or `SIGQUIT`, the gateway stops accepting new connections and drains in-flight DoH requests via a graceful HTTP shutdown (up to 10 seconds) before exiting, rather than dropping active requests immediately. The 10-second grace exceeds the 9-second HTTP write budget by one second, so shutdown does not pre-empt the server's own bounded request/response deadline. `entrypoint.sh` records the first supervised child-exit status in a uniquely created, private temporary directory. The status file is claimed with an exclusive create, so when both children exit between parent polls, the first supervisor to record completion wins rather than a fixed Blocky/gateway check order. The entrypoint then stops the other process and exits with that recorded status; a signal-initiated shutdown exits `0`. It shuts down in order: it first sends `SIGTERM` to the gateway and waits for it to exit, and only then stops Blocky, so Blocky keeps answering while requests drain. The entrypoint polls once per second, but does so by waiting on a background `sleep`, so these signals are acted on immediately rather than after the current poll interval. The supervisor subshells also trap `SIGHUP`, so a hangup sent to the whole process group forwards `SIGTERM` to each child instead of orphaning it. Shutdown also stops that pending `sleep`, so no poll process outlives the entrypoint. Neither process is given a startup delay: until Blocky is listening, `/healthz` returns `503` and DNS queries return `502`.

## Configuration

Unset, empty, non-numeric, or out-of-range numeric values fall back to the defaults in the table below. Boolean values accept case-insensitive `true`/`false`; invalid or empty booleans fall back to the binary parser defaults (`TRUST_PROXY=false`, `TRUST_REQUIRE_IDENTITY=true`). The Docker image normally supplies `TRUST_PROXY=true` through its `ENV`, but explicitly overriding it with an empty or invalid value falls back to `false` (fail closed). `PORT` is the exception: a non-empty malformed or out-of-range value makes `entrypoint.sh` refuse to start, while an unset or blank `PORT` selects `8080`.

| Variable | Default | Allowed range | Meaning |
|---|---|---|---|
| `PORT` | `8080` | 1024–65535 | Fixed public TCP listener port (a leading `:` and leading zeroes are accepted; an empty or ASCII-whitespace-only value selects `8080`). `entrypoint.sh` rejects port `0`, privileged ports, malformed values, and numbers above `65535`, because an ephemeral listener cannot be reached by the container health check. |
| `RATE_LIMIT` | `99` | 1–256 | Requests per client identity per 60-second sliding window. The window length is fixed. Identity is the exact IPv4 address, or the IPv6 address masked to `IPV6_PREFIX`. |
| `IPV6_PREFIX` | `64` | 0–128 | Prefix length used to group IPv6 clients into one rate-limit identity. `0` restores exact per-address identity (the pre-grouping behavior). IPv4 clients are always individual. |
| `MAX_CLIENTS` | `8192` | 1–32768 | Maximum client states in each rate-limiter table. DoH and `/healthz` use separate tables, so the combined ceiling is twice this value. |
| `MAX_CONCURRENT` | `8` | 1–8 | Maximum in-flight DNS requests, covering body parsing and backend work (the slot is released before the response is written to the client). The default and hard cap are both 8, so the variable can only lower the limit. |
| `HEALTH_RATE` | `60` | 1–256 | Per-client-identity request budget for `/healthz` per 60-second window, independent of `RATE_LIMIT`; IPv6 identities use `IPV6_PREFIX` grouping. Excess health requests receive `429`. |
| `TRUST_PROXY` | `false` in the binary, `true` in the Docker image | `true`/`false` (case-insensitive) | Use `CF-Connecting-IP`, then `X-Forwarded-For`/`X-Real-IP` for client identity, when the TCP peer is loopback or belongs to `TRUSTED_PROXIES`; otherwise the TCP peer address is used. |
| `TRUSTED_PROXIES` | link-local, ULA and RFC 1918 ranges when `TRUST_PROXY=true` and this variable is unset; otherwise none | comma-separated IPs/CIDRs | Non-loopback networks whose proxy identity headers are honored when `TRUST_PROXY=true`; loopback is trusted separately unless `TRUST_PROXY=false`. Bare IPs match exactly; invalid entries are ignored. An explicitly empty or all-invalid list trusts no non-loopback networks. |
| `TRUST_SECRET` | unset (disabled) | any non-empty string | Shared secret enabling HMAC-SHA256 verification of the `TRUST_HEADER` client-identity header; the exact value is used as the key (whitespace is preserved), and without a valid signature the header is ignored. |
| `TRUST_HEADER` | `X-Real-Client-IP` | header name | Header carrying the claimed client IP from the trusted edge; the signature arrives in `<name>-Sig`. Used only when `TRUST_SECRET` is set. |
| `TRUST_REQUIRE_IDENTITY` | `true` | `true`/`false` (case-insensitive) | Reject (`503`) requests from a non-loopback trusted proxy that carry no valid client identity, instead of attributing them to the proxy itself. Loopback peers are always exempt. |

The Dockerfile's `ENV` sets `GOMAXPROCS=1`, `GOMEMLIMIT=160MiB`, `RATE_LIMIT=99`, `MAX_CLIENTS=8192`, `MAX_CONCURRENT=8` and `TRUST_PROXY=true`. `IPV6_PREFIX`, `HEALTH_RATE`, `TRUSTED_PROXIES`, `TRUST_SECRET`, `TRUST_HEADER` and `TRUST_REQUIRE_IDENTITY` keep their binary defaults unless set explicitly. `GOGC` is left at the Go default of `100`.

The Blocky backend address (`127.0.0.1:8053`) and DoH path (`/dns-query`) are fixed in the gateway and must match `ports.http` and `ports.dohPath` in `config.yml`; `entrypoint.sh` refuses to start if they differ. It also pins Blocky's DNS listener to `127.0.0.1:5353` and rejects extra TLS/HTTPS or PROXY-protocol listeners. The Blocky config path (`/etc/blocky/config.yml`) is fixed in `entrypoint.sh`.

## Resource tuning

The default values are chosen for the Small tier:

- `GOMAXPROCS=1` — limits each Go process to one thread executing Go code at a time, matching the tier's 0.25 vCPU quota instead of allowing parallel Go execution across the host's full core count. The runtime may still create additional OS threads for goroutines blocked in system calls, so this is not a total thread-count cap. The Dockerfile sets the value for the whole container, and Blocky and the gateway each apply it independently.
- `GOMEMLIMIT=160MiB` — a soft Go-runtime memory target **per process**, not a shared container-wide budget. Both Blocky and `doh-gateway` inherit this environment value independently; aggregate container memory also includes both processes' non-heap/runtime overhead and the OS. Monitor total container usage rather than treating 160 MiB as the combined cap.
- `MAX_CONCURRENT=8` — bounds both request parsing and backend DNS work, which is a better fit for 0.25 vCPU. Requests beyond the limit receive `503` immediately.
- `MAX_CLIENTS=8192` — per-table cap on in-memory rate-limit client states; each limiter map is allocated only when its first request arrives. DoH and `/healthz` have separate tables, so their combined ceiling is 16,384 states at the default. When a table is full, new identities receive `503`; DoH capacity events are logged, while over-budget identities receive `429`. Both tables run a 60-second cleanup sweep and reclaim idle states after 2 minutes (or after the configured window, if longer).
- `IPV6_PREFIX=64` — one of the most common routed subscriber prefix sizes; grouping at `/64` stops in-prefix address rotation from multiplying rate windows. Raise it toward `128` (or set `0`) only if your clients legitimately span a single large prefix with many distinct users.
- `HEALTH_RATE=60` — the public `/healthz` endpoint gets its own budget (60 per 60 s), with IPv6 addresses grouped by `IPV6_PREFIX`, so address rotation within one prefix cannot multiply the budget; the container health check polls every 30 s and stays well under it.
- `TRUST_REQUIRE_IDENTITY=true` — a trusted edge that loses its client-identity headers fails closed (`503`) instead of silently giving every client one shared proxy bucket; loopback is implicitly trusted and exempt from the strict identity requirement, so the in-container health check is unaffected. Pair it with `TRUST_SECRET` at the edge to make identities unforgeable.
- `caching.maxItemsCount=16384` — bounded Blocky cache; this halves cache metadata versus 32,768 entries and leaves more headroom for the gateway, TLS, and Go runtime under a 512 MB container. `caching.cacheTimeNegative=5m` caches negative answers for five minutes.
- `upstreams.strategy=random` — one upstream request per cache miss in the normal path; this avoids the extra upstream fan-out of `parallel_best` and is a better fit for 0.25 vCPU.
- `upstreams.timeout=1200ms` — keeps each failed upstream attempt below the gateway's 3-second request deadline and leaves room for fallback.
- Backend HTTP response headers are capped at 16 KiB and redirects are disabled to keep the loopback-only backend path bounded and non-redirecting. The gateway's backend request deadline is 3 seconds, with a 2.5-second response-header timeout; request, header, and response-body timeouts surface as `504`, while other backend failures surface as `502`. `/healthz` uses a separate 250 ms loopback probe cached for 2 seconds. The public HTTP server uses `ReadHeaderTimeout=2s`, `ReadTimeout=5s`, and `WriteTimeout=9s`. Go starts the write deadline after request headers are parsed, but that deadline also covers handler-side body reads and backend work; the 9-second budget therefore reserves the full 5-second request-read allowance, the 3-second backend deadline, and a 1-second response-writing margin. This prevents a valid slow upload from consuming the response deadline before its backend result can be returned. Graceful shutdown allows 10 seconds, one second longer than the write budget, so it can drain a request that is still within the configured HTTP deadline.
- `connectIPVersion=v4` — avoids unnecessary IPv6 connection attempts for the supplied upstream configuration.
- `queryLog.type=none` — query logging is explicitly disabled. Blocky's own default when `queryLog.type` is unset is `console`, which builds a log entry for every query even if `log.level=warn` then discards the line; `none` makes Blocky skip that per-query work. Prometheus metrics (off by default), prefetching (`prefetching: false`) and blocklists (no `blocking` section) are likewise disabled; blocking is performed by the HaGeZi upstreams, not by Blocky. Blocky's REST API remains bound to the loopback HTTP listener, while `pprof.enable: false` disables its profiler endpoints; neither is proxied by the gateway.
- Blocky's default `upstreams.init.strategy` (`blocking`) is left unchanged.
- Gateway observability is limited to startup, listen failure, shutdown-drain, backend transport failures (connection and response-read errors, `502`/`504`), and rate-limiter capacity messages on the standard logger (stderr). The last two are throttled to at most one line per 10 seconds each, with a count of suppressed messages appended, so request floods cannot turn logging into a resource drain. Invalid-but-delivered upstream responses (`502`) and client disconnects are not logged.

These are capacity-oriented defaults, not a guarantee of a fixed users-per-second number. Real capacity depends heavily on cache hit rate, DNS response sizes, upstream latency, and the traffic pattern.

## Upstream bootstrap

Blocky uses the configured `bootstrapDns` IPs to reach the named HTTPS upstreams without relying on the container's ordinary resolver for those bootstrap lookups. The upstream URLs remain hostname-based so normal TLS certificate and SNI handling is preserved.

| Name | Endpoint | Bootstrap IPv4 |
|---|---|---|
| HaGeZiDNS1 | `https://root.hagezi.org/dns-query` | `188.34.161.210` |
| HaGeZiDNS2 | `https://wurzn.hagezi.org/dns-query` | `159.69.155.94` |
| HaGeZiDNS3 | `https://juuri.hagezi.org/dns-query` | `95.217.163.17` |

## Local test

Build and run the same single-container image locally:

```sh
docker build -t blocky-doh .
docker run --rm -p 8080:8080 -e TRUST_PROXY=false blocky-doh
```

To validate the Blocky configuration locally with the same pinned release, run `blocky validate -c config.yml` using a Blocky v0.38.0 binary. The Docker builder pins Go 1.27.5 and Blocky v0.38.0; it runs `go vet ./...`, the full Go test suite, and a `CGO_ENABLED=0` gateway build, then validates the packaged Blocky config and syntax-checks the packaged entrypoint with `sh -n`.

To run the Go and shell checks without Docker, use Go 1.27.5 or newer to match the Docker builder (the module itself declares Go 1.27). Set `GOTOOLCHAIN=local` to prevent automatic toolchain downloads, and use `CGO_ENABLED=0` to match the container build:

```sh
export GOTOOLCHAIN=local
export CGO_ENABLED=0
sh -n entrypoint.sh
go vet ./...
go test -count=1 ./...
# Repeat PORT fixtures with a UTF-8 parent locale; the entrypoint pins its
# own whitespace validation to the ASCII C locale.
LC_ALL=C.UTF-8 go test -run '^TestEntrypointPublicPortGuard$' -count=1
# Optional stress repeat; the full suite already tests both exit orderings.
go test -run '^TestEntrypointSupervisorKeepsFirstChildExitStatus$' -count=10
# Optional: run the race detector when cgo is available.
CGO_ENABLED=1 go test -race -count=1 ./...
# Reproduce the static gateway build used by the container image.
go build -trimpath -ldflags="-s -w" -o doh-gateway .
```

For runtime-shell parity, the Go suite can also be run with BusyBox `sh` and `awk` first in `PATH`; the configuration-guard tests invoke both utilities through `PATH`. On Linux with BusyBox installed, run this from the project root to give those two applets priority without replacing the host tools:

```sh
set -eu
busybox_bin="$(command -v busybox)"
busybox_dir="$(mktemp -d)"
trap 'rm -rf "$busybox_dir"' EXIT
"$busybox_bin" sh -n entrypoint.sh
ln -s "$busybox_bin" "$busybox_dir/sh"
ln -s "$busybox_bin" "$busybox_dir/awk"
PATH="$busybox_dir:$PATH" go test -count=1 ./...
```

This checks shell syntax with BusyBox itself, then runs the listener-guard regression suite with the same `sh` and `awk` applets supplied by the Alpine runtime image. `set -eu` makes the recipe stop at the first failed check.

Run `shellcheck -s sh entrypoint.sh` as an optional extra check when ShellCheck is installed. The Go suite also executes the `entrypoint.sh` configuration guard against the shipped `config.yml` and 69 configuration and 21 `PORT` fixtures (including non-breaking-space rejection, alongside valid and invalid port forms; the validator forces `LC_ALL=C` so whitespace handling is locale-independent), so it must run from the project root with `config.yml` and `entrypoint.sh` present. Its other tests cover request decoding and validation, limiter and eviction behavior, upstream failure mapping, real HTTP chunked-transfer truncation, concurrency-slot release, trusted-proxy identity rules, byte-for-byte handling of the `TRUST_SECRET` HMAC key (whitespace is preserved in the verifier; the environment read itself is not unit-tested) health-probe behavior, and the entrypoint's signal handling (it runs the real script with stand-in Blocky and gateway programs, then checks that each of `SIGINT`, `SIGTERM`, `SIGHUP` and `SIGQUIT` stops both children and removes the supervision directory). A TLS-backed HTTP/2 integration test also verifies that bodyless GET/OPTIONS requests are accepted and that declared- or unknown-length request bodies on those methods are rejected before backend work. The Alpine builder runs them with BusyBox `sh` and `awk`, the same utilities the runtime image provides; local runs use the host's `sh` and `awk`.

The `TestGatewayHTTPTimeoutsCoverRequestAndShutdownBudgets` regression test also checks the production server settings: a 5-second `ReadTimeout`, a 9-second `WriteTimeout` covering the bounded request-read and backend phases plus a 1-second response margin, and a 10-second graceful-shutdown budget that exceeds the write deadline by one second.

`docker-compose.yml` (service `hagezi-doh`, port `8080:8080`, `restart: unless-stopped`) pins `TRUST_PROXY=false` for the same reason: a plain local compose setup has no trusted load balancer in front, so forwarded headers must be ignored.

The public container listener will be at `http://127.0.0.1:8080` locally. DoH clients should use `/dns-query` over HTTPS only when a valid TLS endpoint is in front of the container.

## DoH test

POST a DNS wire-format body:

```sh
curl -sS \
  -H 'content-type: application/dns-message' \
  --data-binary @query.bin \
  http://127.0.0.1:8080/dns-query \
  -o response.bin
```

For a GET request, the `dns` query parameter is unpadded base64url containing the DNS wire-format message.

## SnapDeploy policy note

This project is a DNS resolver/DoH service, not a general-purpose HTTP/SOCKS proxy, tunnel, VPN panel, or remote shell. SnapDeploy documents restrictions on proxies/tunnels and a per-IP request limit on its shared `containers.snapdeploy.app` domain. Traffic on a custom domain is outside that shared-domain limit, but custom domains currently require an Always-On container. See the [SnapDeploy scaling and traffic rules](https://snapdeploy.dev/docs/scaling) and [free-tier limits](https://snapdeploy.dev/docs/free-tier) before deployment; platform terms and limits can change. The linked platform rules, the Blocky release/security baseline, and the pinned checkout action were rechecked on 2026-12-30; verify the linked sources again before a later deployment because platform policies and upstream releases can change.

## Project files

| File | Purpose |
|---|---|
| `main.go` | DoH gateway: limiter (IPv6 prefix grouping), trusted-proxy gating, validation, proxying, rate-limited health check. |
| `main_test.go` | Unit tests and startup-guard regression tests against the shipped config and invalid YAML fixtures; run during `docker build`. |
| `go.mod` | Go module definition (`go 1.27`, no external dependencies). |
| `Dockerfile` | Single-builder-stage build and Alpine runtime image. |
| `entrypoint.sh` | Starts and supervises Blocky and the gateway; validates the fixed loopback `ports.dns`/`ports.http` scalar addresses, the default DoH path, boolean `ports.freeBind`, no extra TLS/HTTPS or PROXY-protocol listeners, and a fixed public port in the range 1024–65535; rejects unsupported YAML syntax and ambiguous listener mappings. |
| `config.yml` | Blocky configuration. |
| `docker-compose.yml` | Local run with `TRUST_PROXY=false`. |
| `.dockerignore` | Deny-by-default allow-list: only the files the Dockerfile `COPY`s (`go.mod`, `main.go`, `main_test.go`, `config.yml`, `entrypoint.sh`) enter the build context, so unrelated edits never invalidate the build cache. |
| `.github/workflows/Keep-Alive.yml` | Workflow scheduled daily at 03:17 UTC on the default branch, with manual dispatch on branches (tag refs are skipped). The checkout step pins `actions/checkout` to immutable commit `3d3c42e5aac5ba805825da76410c181273ba90b1` (`v7.0.1`) rather than following the movable `v7` tag. Runs are serialized per branch with GitHub Actions' default `queue: single` behavior: one run can be active and at most one can be pending. A new run replaces the existing pending run, so this is a coalescing slot rather than a FIFO queue; intermediate pending manual dispatches can be dropped. Each run checks out the current branch tip. If a push fails, the job fetches the latest branch tip, resets its local checkout to that tip, and recreates the keep-alive marker commit before retrying (up to three attempts). It does not rebase or force-push: a concurrent commit—including one that also changed `keep-alive.txt`—remains in branch history. Each retry rewrites only the marker with a fresh UTC timestamp; if the timestamp is unchanged, the workflow skips the empty commit. |
| `keep-alive.txt` | Timestamp refreshed by the keep-alive workflow. |
| `CHANGELOG.md` | Notes for the latest modification set. |
| `LICENSE` | License text. |

## Changelog

See [`CHANGELOG.md`](CHANGELOG.md) for the notes on the latest modification set.

## 🔗 Related projects (not part of this repository)

The services below are maintained separately and are **not** part of this repository, its build pipeline, or its release cycle. They are listed here for convenience only.

### 🌐 Free DNS Services

High-performance DNS utilizing HaGeZi Blocklists (Multi Pro + TIF).

| Blocklist | DNS-over-HTTPS (DoH) |
| :--- | :--- |
| Multi Pro + TIF | `https://freedns.koyeb.app/dns-query` (Recommended) |
| Multi Pro + TIF | `https://dns.mydoh.workers.dev/dns-query` (Recommended) |
| Multi Pro + TIF | `https://dns-pi.vercel.app/api/doh/dns-query` (Recommended) |
| Multi Pro + TIF | `https://dnssix.netlify.app/api/doh/dns-query` |
| Multi Pro + TIF | `https://dns-93aca.containers.snapdeploy.app/dns-query` |
| Multi Pro + TIF | `https://doh-93aca.containers.snapdeploy.app/dns-query` |

### ⚡ Bandwidth Hero Server

A lightweight image optimization proxy designed to slash bandwidth usage and accelerate web browsing.

Bandwidth Hero Server fetches remote images, compresses them on the fly, and delivers optimized versions to the client. This significantly reduces data consumption while improving page load performance.

🖥️ **Live Demo:** [Bandwidth Hero](https://bhserv.netlify.app/).

## Supporting the Project

If you find this project useful, donations are appreciated:

- **Bitcoin**: `1HntwKxyqGCfnSGvGLMUTRAqLnTvLarAQP`

## License

See [`LICENSE`](LICENSE).
