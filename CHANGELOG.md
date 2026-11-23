# Changelog

Entries use the [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) style. Only the latest modification set is kept here.

## [Unreleased] - 2026-11-24

Full read of every project file (Go sources and tests, shell configuration guard and supervisor, Dockerfile, `.dockerignore`, configuration, compose file, workflow, README, CHANGELOG, LICENSE). No Go source changed and no project version bump.

### Changed

- `entrypoint.sh`: the three duplicated kill-and-reap blocks in `shutdown()` are replaced by one `stop_pid` helper. The stop order is unchanged: the poll `sleep`, then the gateway (so Blocky keeps answering while in-flight requests drain), then Blocky.

### Fixed

- `README.md`: removed the claim that the `/dns-query` non-canonical-path `307` redirect was "verified against the pinned Go 1.27.4 toolchain". No toolchain was run, and the previous CHANGELOG said so. The sentence now points to the test that covers it, `TestNonCanonicalDoHPathRedirectsWith307`.
- `README.md`: the `IPV6_PREFIX` threat-model note said "a stricter prefix". A shorter prefix (for example `/48`) groups more addresses, so the wording is now "a shorter prefix ... at the cost of grouping more users into one identity".
- `README.md`: the trust-boundary statements overstated the guarantee. They said `TRUST_PROXY` "cannot be abused on a directly reachable public port". That holds only while the TCP source address the gateway sees is public. Docker's userland proxy, or NAT that rewrites the source, can present the bridge gateway (`172.17.0.1`), which falls inside the default RFC 1918 trust list, so its `X-Forwarded-For` is honored. The client-IP and Architecture sections now state this, with the remedy: `TRUST_PROXY=false` for a directly published port, or an explicit `TRUSTED_PROXIES`. The image default is unchanged.

### Removed

- `README.md`: the Configuration paragraph repeated every table row. It now states only the fallback rules and the `PORT` exception; the table is the reference.
- `README.md`: the single-paragraph list of test cases restated `main_test.go`. It is now a short summary with the fixture counts (69 configuration, 19 `PORT`).

### Verified

- `sh -n entrypoint.sh` passes.
- Guard replay: the case tables in `TestEntrypointConfigGuard` (69) and `TestEntrypointPublicPortGuard` (19) were parsed from `main_test.go` and run against the real `entrypoint.sh` under `dash` with the host `mawk`. Result: 0 mismatches. The guard prefix (everything before the supervision marker) is byte-identical to the previous version, so the Go test's extraction boundary is unaffected.
- Differential fuzz of the guard against PyYAML's effective `ports` mapping: 4,200 generated configurations over four seeds, of which 26 were accepted by the guard. Each accepted configuration that PyYAML parsed resolved to the fixed contract (`dns` = `127.0.0.1:5353`, `http` = `127.0.0.1:8053`, no extra listeners), so no fail-open was found. One accepted configuration was invalid YAML (an indented `key: value` line continuing a plain scalar). Blocky would refuse to start on it, so it fails closed at startup and is not a listener bypass. The guard does not parse blocks other than `ports`, by design. Some safe configurations are refused (for example `freeBind: yes`); this is the documented conservative behavior.
- Supervisor lifecycle, original versus edited, run as real processes with stub binaries: SIGTERM exit `0`, SIGINT exit `0`, Blocky exiting `3` propagates `3`, gateway exiting `0` propagates `0`. In every case there are no orphaned processes and no leftover status directories. Stop order is gateway, then Blocky, in both versions.
- Dead-code scan of `main.go` and `main_test.go`: no production identifier is unused or used only by tests, and no struct field is left unread.

### Not verified

- No Go toolchain or network was available, so the Go sources and tests were not compiled or run (`go vet`, `go test`, `-race`). The Go files were reviewed by reading and are unchanged in this set. No defect in them was confirmed.
- The guard was tested with `dash` and `mawk`, not the runtime's BusyBox `sh` and `awk`.
- `golang:1.27.4-alpine3.24`, `alpine:3.24`, `BLOCKY_VERSION=v0.36.0` and `.github/workflows/Keep-Alive.yml` (`actions/checkout@v7`) could not be checked offline. If the checkout step fails, pin a published release.
- Not changed, by design: the image keeps `TRUST_PROXY=true`, which SnapDeploy requires. Operators publishing the port directly must set `TRUST_PROXY=false`, as described in the README.
