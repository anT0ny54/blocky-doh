# Changelog

Entries use the [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) style. Only the latest modification set is kept here.

## [Unreleased] - 2026-11-24

Review of every project file (Go sources and tests, shell configuration guard, Dockerfile, configuration, workflow, README). No project version bump.

### Fixed

- `README.md` said the configuration guard rejects "listener keys, or `freeBind` keys" and document markers "within the listener configuration". Both contradicted the guard and the README's own `freeBind` description, which supports a boolean `freeBind`. The README now states that `---`/`...` and `%YAML`/`%TAG` are rejected anywhere in the file, that duplicate listener keys, duplicate `freeBind` keys and non-boolean `freeBind` values are rejected, and that a boolean `freeBind` is accepted.

### Changed

- `entrypoint.sh` configuration guard: quote stripping was written out inline in four places (list items, `dohPath`, `dns`, `http`). It is now one `unquote()` helper. The block-scalar and unterminated-quote checks, which were duplicated for key lines and list items, are now one `unsupported_scalar()` helper. Behavior is unchanged. The temporaries `dns_first`, `dns_last`, `dns_candidate`, `http_first`, `http_last` and `http_candidate` were removed.

### Removed

- Redundant `tls`/`https` forbidden-listener check in `emit_values`. The listener key line already sets `forbidden_listener` for every direct `tls` or `https` key, so this check could never change the result.

### Verified

- The 69 configuration-guard cases and 19 public-port cases from `main_test.go` were extracted by a script and run against the shipped `entrypoint.sh` using `sh` with `mawk`. All 88 match their expected accept or reject outcome, both before and after this change set.
- Differential fuzzing: 5,500 generated YAML-like configurations (about 1,280 accepted by the original guard). The original and refactored guards gave identical accept or reject decisions for every one.
- `sh -n entrypoint.sh` passes.
- Reference counting over `main.go` and `main_test.go` found every function, constant, variable and error value in use, so no dead Go code was found.

### Reviewed, unchanged

- `main.go` and `main_test.go` were read in full. Static review found no defect, so no Go code was changed. The README's numeric claims (99 requests per 60 s, 8 concurrent requests, 743 resource records, 10,923 and 10,927 character query bounds, 16 KiB header cap, 250 ms and 2 s health probe, bootstrap IPs) match the code.
- `Dockerfile`, `docker-compose.yml`, `config.yml`, `.dockerignore`, `go.mod` and the keep-alive workflow are consistent with the README (Go 1.27.4, Blocky v0.36.0, Alpine 3.24, health check, runtime permissions).
- The Dockerfile `ENV` values that repeat binary defaults (`RATE_LIMIT`, `MAX_CLIENTS`, `MAX_CONCURRENT`) are deliberate production pins and are documented.

### Not verified

- No Go toolchain, Docker, or network access was available. `gofmt`, `go vet`, `go test`, `go test -race`, the Docker image build, and `blocky validate` were not run. The Go code is unchanged, but the Go suite that exercises the changed guard has not been executed in this environment.
- ShellCheck is not installed. The guard was checked with `mawk` only, not BusyBox `awk`.
- `.github/workflows/Keep-Alive.yml` pins `actions/checkout@v7`. That tag could not be confirmed offline. If the workflow fails at the checkout step, pin a published release.
