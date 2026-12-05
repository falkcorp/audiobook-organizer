### Changed

- CI: the `Go Vet & Build` check is now a job in `ci.yml` (`go-vet-build`) instead of a job of the shared Minimal CI workflow. It restores and saves the Go build cache through the same per-flavour action as the other Go jobs (flavour `linux-vet-build`), so a cold run no longer starts cold again: the old job restored one exact key that a cancelled run never wrote. It has a limit on each step (vet 13 minutes, build 6 minutes, job 24 minutes) and saves the cache even when a step times out. The check is not a required check.
- CI: the Go build cache save action takes `complete`. A job whose build step timed out or failed (`vet-darwin`, `vet-integration` and `go-vet-build` pass it) saves its partial cache under a per-run `-partial-` key, so the exact key stays free for the next run that finishes. Before, a pull request's first run that timed out saved its half-built cache under the exact per-PR key and every later push to that PR reused the half-built cache without saving a better one.

### Fixed

- CI: the `vet-darwin` 25-minute run on 2026-11-29 was not a step limit failing to fire. The step was killed at 6 minutes 48 seconds with "The runner has received a shutdown signal" (exit code 143) and the runner then hung until the 20-minute job limit plus the runner's 5-minute cancel grace. The `Minimal CI / Go Vet & Build` runs cancelled at exactly 1200 seconds were the same event under a 15-minute limit. The step limits are unchanged (successful runs took at most 853 seconds against a 1020-second limit).
