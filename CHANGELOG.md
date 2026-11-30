# Changelog

Entries use the [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) style. Only the latest modification set is kept here.

## [Unreleased] - 2026-12-01

### Changed

- `README.md`: added a reproducible Linux command for running the configuration-guard tests with BusyBox `sh` and `awk` first in `PATH`.
- Corrected the previous review's project line count from 4,665 to 4,667; the project contains 13 files.

### Reviewed

- Rechecked the Go gateway, complete regression suite, shell listener guard and supervisor, Docker build/runtime configuration, Blocky configuration, Compose file, GitHub workflow, and project documentation.
- Confirmed the existing IP-bracket validation fix and regression tests remain present, and the Blocky `v0.37.0` and Go `1.27.4-alpine3.24` pins remain available upstream. The configuration does not enable Blocky's built-in DNSSEC validator.
- No further dead code, safely removable duplication, conflicting behavior, or justified Go/shell implementation changes were found in this pass.

### Verified

- `go test -count=1 ./...`, `go vet ./...`, `CGO_ENABLED=1 go test -race -count=1 ./...`, and a `CGO_ENABLED=0` static build passed using Go 1.23.2 in an isolated verification copy with a temporary module directive adjustment; the delivered `go.mod` remains `go 1.27`.
- The complete Go suite also passed with BusyBox `sh` and BusyBox `awk` first in `PATH`.
- `sh -n entrypoint.sh`, BusyBox `sh -n entrypoint.sh`, and `gofmt -l main.go main_test.go` passed.
- The 69 configuration-guard fixtures and 19 `PORT` fixtures passed with both the host shell/awk and BusyBox shell/awk.

### Not verified

- Go 1.27 was not available locally, so the project was not tested with its declared toolchain.
- Docker/Podman and ShellCheck are unavailable. The Blocky v0.37.0 build, Blocky config validation inside the Docker builder, full image build, and ShellCheck were not run.
