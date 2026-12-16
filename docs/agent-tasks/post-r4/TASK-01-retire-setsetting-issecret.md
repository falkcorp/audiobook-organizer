<!-- file: docs/agent-tasks/post-r4/TASK-01-retire-setsetting-issecret.md -->
<!-- guid: 7157d6ce-7246-4dd6-af58-a2a072c0a7f1 -->

# TASK-01: Remove the dead `isSecret` parameter from `SetSetting`

**Gate:** EXECUTE AUTONOMOUSLY. Worktree, PR, admin-merge (see `docs/agent-tasks/HANDOFF.md` §4). Do not deploy.
**Priority:** P2 · **Effort:** M (mechanical, wide) · **Recommended:** any careful Go implementer · **Depends on:** none

## ⛔ START HERE

```bash
cd /path/to/audiobook-organizer            # your clone
git fetch origin
git worktree add ../audiobook-organizer-setsetting -b agent/retire-setsetting-issecret origin/main
cd ../audiobook-organizer-setsetting
```

Read `CLAUDE.md` first. Do NOT run `go work init`.

## Why

R3 (v0.234.0) retired HEAD's settings encryption. Secrets live in core's
keyring (`module.Deps.Secrets`) now. `PebbleStore.SetSetting`
(`internal/books/store/settings.go`) still takes `isSecret bool`, and when it is
`true` it returns `ErrSecretSettingsRetired`. Every production caller passes
`false`, so the parameter can only produce an error. It is still threaded through
~95 files: interfaces, adapters, mockery mocks and call sites.

The R3 plan noted this as "real fix, mechanical; offered to the owner as a
follow-up". CLAUDE.md's "Fix It Right" rule applies: remove it properly, don't
leave a shim.

## Facts at main `69c9317c` (verify; counts move)

- Signature today: `SetSetting(key, value, typ string, isSecret bool) error`.
- Implementations and adapters (non-test):
  - `internal/books/store/settings.go:69` (`PebbleStore`)
  - `internal/books/store/mock_store.go:1965` (hand-written `MockStore`)
  - `internal/plugins/dedup/deps_books.go:287` (`booksWriter`)
  - `internal/plugins/maintenance/deps_jobs.go:658` (`booksJobsStore`)
  - `internal/server/external_id_backfill.go:134` (`externalIDStoreAdapter`, param named `internal`)
- Mockery mocks: `internal/books/store/mocks/mock_store.go`,
  `internal/server/handlers/operations/mocks/mock_operations_store.go`, and any
  other mock `grep` finds. Regenerate them with `make mocks`. Never hand-edit
  generated mocks. `make mocks-check` must pass.
- `grep -rln 'SetSetting(' --include=*.go .` lists ~95 files.
- `core/archtest/tasklint/testdata/.../store.go` has its own `SetSetting(key, value string)`
  fixture. It is unrelated, so leave it.
- The `Setting.IsSecret` JSON field (`is_secret`) is **persisted** on existing prod
  rows. **Keep the struct field** so old rows still decode, and keep
  `internal/books/reset_hook.go`'s read of it (line ~273). Only the write
  parameter goes.
- Stale comment: the `GetAllSettings` doc comment still says
  "books' guardAgainstKeyRegeneration uses the list…". That function was
  deleted in R3-03, so rewrite the comment to say why it still fails rather
  than returning a partial list, or drop that clause if nothing depends on it now.

## What to do

1. Change the signature to `SetSetting(key, value, typ string) error` on every
   interface and implementation. Delete the `isSecret` branch and the
   `ErrSecretSettingsRetired` sentinel if nothing else uses it. Write
   `IsSecret: false` explicitly, or omit the field.
2. Update every caller. Use `gopls`/`gofmt -r` or a careful script; check every
   hit by reading it.
3. Tests: delete `coverage_test.go`'s `ErrSecretSettingsRetired` assertion along
   with the sentinel. Add or keep one test that a row stored with
   `"is_secret":true` still decodes through `GetSetting`/`GetAllSettings`.
4. `make mocks`, then run `go build ./... && go vet ./...` and the affected
   package tests: `go test ./internal/books/store/... ./internal/server/... ./internal/plugins/...`.
   Then run the guards that bite signature changes: `make mocks-check`,
   `make lint-deadcode-ratchet`, `make sdkguard`. `pkg/plugin/sdk` may expose
   `SetSetting`; if it does, the SDK surface changes too.
5. Add a headerless `changelog.d/` fragment (Changed: internal API only, no user effect).

## Done when

- `grep -rn 'isSecret' --include=*.go . | grep -v _test` shows no `SetSetting` parameter.
- Build, vet, the listed tests and the guards pass locally. The PR is merged.

## Don't

- Don't remove `Setting.IsSecret` or change the stored JSON shape.
- Don't touch core's keyring or the `secrets` commands.
