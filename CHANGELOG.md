# Changelog

Entries use the [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) style. Only the latest release and modification set are kept here.

## [1.0.2] - 2026-12-30

### Fixed

- `entrypoint.sh`: `SIGHUP` and `SIGQUIT` are now trapped alongside `SIGINT` and `SIGTERM`. Before this, a `SIGHUP` or `SIGQUIT` ended the shell by its default action, which skipped the `EXIT` cleanup: Blocky and the gateway kept running as orphans and the supervision directory in `$TMPDIR` leaked.
- `entrypoint.sh`: the supervisor subshells also trap `SIGHUP`. A hangup sent to the whole process group would otherwise end a subshell and orphan its child; now it forwards `SIGTERM` to that child.
- `entrypoint.sh`: shutdown ignores `SIGINT`, `SIGTERM`, `SIGHUP` and `SIGQUIT` while it drains, so a repeated signal cannot interrupt the ordered gateway-then-Blocky stop.

### Removed

- `main.go`: the redundant section-count pre-check in `validateDNSMessage` (`5+records*11 > len(message)-12`). The record walk that follows already bounds every read against the message length and rejects any count the message cannot hold, so the check added no protection. Accept/reject behavior is unchanged, including the 743-record limit.

### Changed

- `main.go`: `gatewayVersion` is `1.0.2`, which also sets the backend `User-Agent`.
- `main_test.go`: `TestEntrypointSignalsStopSupervisedChildren` runs the real entrypoint with stand-in Blocky and gateway programs and checks that each of the four signals stops both children and removes the supervision directory.
- `README.md`: version and shutdown/test notes cover the four signals.

### Review

- Read every project file: `main.go`, `main_test.go`, `entrypoint.sh`, `README.md`, `CHANGELOG.md`, `Dockerfile`, `docker-compose.yml`, `config.yml`, `.dockerignore`, the keep-alive workflow, `go.mod`, `LICENSE` and `keep-alive.txt`.
- Searched for unused functions, constants and variables in `main.go`, and for unused awk helpers and shell variables in `entrypoint.sh`; none found beyond the pre-check above.
- Checked README and CHANGELOG statements against the code, including the 743-record limit, the 10,927-character GET bound, status-code table, timeouts, the 69 configuration and 21 `PORT` fixtures, and the 94 test functions. All agree with the code.

### Verified

- The `validateDNSMessage` change was checked by a 300,000-case equivalence test of the old and new logic, with no differences in accept/reject results.
- The `entrypoint.sh` configuration guard and `PORT` check were exercised under `sh` and `awk` with valid and invalid inputs. Each signal (`SIGINT`, `SIGTERM`, `SIGHUP`, `SIGQUIT`) stops both children and removes the supervision directory, and the first child's exit status is kept in both exit orders.

### Not verified

- The Go toolchain was not available in the review environment, so `go vet ./...`, `go test -count=1 ./...` and the Docker image build were not run. Run them before publishing.
