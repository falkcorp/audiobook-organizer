### Fixed

- Nightly bot PRs (split readiness, ratchet lowering) are opened again. Both jobs looked their branch up with `gh pr view`, which also finds the merged PR of an earlier night, so every run since the first merge edited that closed PR (#4514, #4420) and its new push had no PR. They now reuse only an open PR. The split-readiness record is folded up to 2026-12-15.
- SC8: the check that builds `web/` against the packed `@mediacore/*` tarballs now gives the temp copy `scripts/ci/ensure_core_web.sh` (with no `core/web` beside it, so it builds nothing); the build failed before on the missing script, not on the packages.
- SC5: the SDK test kits (`authtest`, `rbactest`, `indextest` ...) have no tests of their own by design and were reported at 0 %. The readiness coverage now measures them through the tests that run them (`core/scripts/ci/core_kit_coverage.py`, `-coverpkg`); the total is unchanged.

### Security

- Go toolchain pinned to go1.27.5 everywhere (Makefiles, `.envrc`, both Dockerfiles with re-pinned `golang:1.27.5-alpine` digests, Woodpecker, every workflow). Fixes the six standard-library findings govulncheck reported for core (SC9), among them GO-2026-7037 in net/http and mime/multipart.

### Changed

- Core version 0.2.0 (`version.Version` and the three `@mediacore/*` packages in lockstep), so the next production release records the first core checkpoint since R2 (`refs/core-checkpoints/v0.2.0`). SC1 counts from 0.2.0 (`SC1_FIRST_CHECKPOINT`).
