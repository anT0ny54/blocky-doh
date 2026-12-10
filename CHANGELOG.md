# Changelog

Entries use the [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) style. Only the latest modification set is kept here.

## [1.0.0] - 2026-12-11

Version is unchanged. This set is a review pass with one log-text fix and one workflow cleanup; no request-handling, limiter, DNS-validation or configuration-guard behavior changed.

### Reviewed

- Every project file was read in full: `main.go`, `main_test.go`, `entrypoint.sh`, `Dockerfile`, `config.yml`, `docker-compose.yml`, `.dockerignore`, `go.mod`, `LICENSE`, `.github/workflows/Keep-Alive.yml`, `keep-alive.txt`, `README.md`, and this changelog.
- Dead and redundant code: every function, type, constant and package-level variable in `main.go` is referenced beyond its declaration, and every `main_test.go` helper is used. The remaining redundancy is intentional defense in depth (for example the 255-hop DNS name cap, and the question-name walk in `dnsQuestionEqual`, which compares canonical names separately from wire validation).
- Conflicts: `README.md`, `Dockerfile`, `config.yml`, `docker-compose.yml` and `entrypoint.sh` agree on the listener addresses, backend path, upstream hosts, bootstrap IPs, defaults, environment ranges and status codes. The README's fixture counts (69 configuration and 20 `PORT`) match `main_test.go`. The derived figures were rechecked: the 10,923 and 10,927 GET query bounds, the 743 resource-record ceiling, and the 16,384-state combined limiter ceiling.
- Bugs: no defect was confirmed in the Go code, the shell guard, the Dockerfile or the configuration.
- Shell configuration guard: the 69 configuration and 20 `PORT` fixtures from `main_test.go` were replayed against `entrypoint.sh` under `dash` with `mawk` as `awk`, and all verdicts match. To confirm the replay can fail, one guard check was removed in a scratch copy; 27 fixtures then failed. Further listener-hiding inputs (duplicate and quoted `dns` keys, quoted and explicit `tls` keys, `tls: null`, `?` keys, trailing `#` without whitespace, list items after a scalar) were all rejected. The two inputs accepted sit outside the `ports` mapping and are documented as governed by Blocky's own schema.

### Changed

- `main.go`: the startup log line reads `starting on` instead of `listening on`. The line is written before the socket is bound, so the old wording reported a state that had not yet been reached. A bind failure is still reported by `log.Fatalf`.
- `README.md`: the `Keep-Alive.yml` row in the project-files table states the schedule (daily at 03:17 UTC, plus manual dispatch) and that every run commits a new timestamp.
- `.github/workflows/Keep-Alive.yml`: the step is renamed `Commit and push keep-alive update`.
- `CHANGELOG.md`: rewritten to describe only this modification set.

### Removed

- `.github/workflows/Keep-Alive.yml`: the `No changes to commit` branch. The timestamp written by the previous step changes on every run, so the staged diff is never empty and the branch could not run.

### Considered and not applied

- Optimizations on the request path: a second clock read in `checkWithClock` on the capacity path (moving the sample would break the documented ordering of samples taken after the client-state lock), the second walk of DNS names in `dnsQuestionEqual`, `url.ParseQuery` on GET queries, and a second parse of IPv6 identities in `limiterKey`. Each saves nanoseconds per request on a path already bounded at 10,927 bytes.
- Supervisor poll: the one-second background `sleep` remains because `wait -n` is not POSIX `sh`, and the cost is one fork per second.
- Dockerfile: the `coreutils`, `GO_SKIP_GENERATE` and `GO_BUILD_FLAGS` settings are kept. The first is needed for the pinned Blocky Makefile's GNU `date`; the other two were not checked against Blocky's Makefile in this environment.
- Earlier decisions still stand: pooling the POST body buffer, passing parsed `netip.Addr` through `clientIdentity`, and rewriting GET query parsing.

### Not verified

- The Go toolchain and network access were unavailable, so `go vet`, `go test`, `go test -race` and the Docker build were not run. The only Go change is a string literal inside `log.Printf`, which was checked by diff.
- `actions/checkout@v7` in `.github/workflows/Keep-Alive.yml` could not be checked against published releases. If that tag does not exist, the scheduled keep-alive job will fail. Confirm the version before relying on the workflow.
- The Go test suite, the BusyBox `sh` and `awk` runs described in the README, and `shellcheck` were not executed here.
- The configuration guard's checks are scoped to the `ports` block and do not reject unknown top-level keys; Blocky's own schema validation governs those.
