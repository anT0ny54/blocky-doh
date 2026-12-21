# Changelog

Entries use the [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) style. Only the latest modification set is kept here.

## [1.0.1] - 2026-12-22

### Removed

- `entrypoint.sh`: removed the `INT` signal from the `run_supervised` child trap (now `trap forward_term TERM`). The child runs as a background job, which starts with `SIGINT` ignored; POSIX shells cannot trap an ignored signal, so the `INT` handler could never run. The parent still handles `INT` and stops children with `TERM`, so runtime behavior is unchanged.

### Changed

- `main.go`: gateway version constant `1.0.0` → `1.0.1` (startup log line).
- `README.md`: version header updated to `1.0.1`.
- `CHANGELOG.md`: reduced to this latest modification set only.

### Reviewed

- Read every project file in full: `main.go` (1,203 lines), `main_test.go` (2,634 lines), `entrypoint.sh`, `Dockerfile`, `config.yml`, `docker-compose.yml`, `.dockerignore`, `go.mod`, `README.md`, `CHANGELOG.md`, `LICENSE`, `keep-alive.txt`, and the Keep-Alive workflow.
- Checked every constant and variable for references; none are unused.
- Cross-checked README claims against code and config: listener addresses, status-code table, environment variable ranges and defaults, record-count ceiling (743), and fixture counts (69 configuration, 20 `PORT`). All matched.
- Re-examined the limiter lock ordering, eviction, DNS validation, upstream body framing, and trusted-proxy identity logic. No defect was confirmed.

### Verified by execution

- `sh -n entrypoint.sh` passed.
- The supervisor's first-exit-status behavior was exercised for both child orderings with the edited function.
- A POSIX probe confirmed that an `INT` trap set inside a backgrounded subshell does not fire.

### Not verified

- No Go toolchain or network was available in this environment, so `go vet`, `go test`, the race detector, and the Docker build were not run. Run `go test ./...` before deploying.
- `actions/checkout@v7` in the Keep-Alive workflow and the `GO_BUILD_FLAGS` / `GO_SKIP_GENERATE` build arguments in the Dockerfile were not checked against their upstream definitions.
