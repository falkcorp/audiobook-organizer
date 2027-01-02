### Changed

- The platform core moved to its own public repository, [falkcorp/mediacore](https://github.com/falkcorp/mediacore), under Apache-2.0. This repository now takes it as a published version, 0.4.0: the Go module `github.com/falkcorp/mediacore` and the npm packages `@mediacore/api-client`, `@mediacore/ui-kit` and `@mediacore/shell`. The `core/` directory, its CI workflow and its gates are gone from here; `make core-pin-check` fails when `go.mod` and `web/package-lock.json` name different versions, or when `core/` or a `replace` comes back. Nothing changes for a running server.
- `COMMERCIAL.md` says how to ask for a commercial license.
