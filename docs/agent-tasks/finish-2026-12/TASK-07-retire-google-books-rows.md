<!-- file: docs/agent-tasks/finish-2026-12/TASK-07-retire-google-books-rows.md -->
<!-- guid: 0bf5d933-53d9-4c88-91ef-2dc17dfe9bc2 -->

# TASK-07: retire the two Google Books daily-limit settings

**Model:** Opus · **Priority:** P3 · **Effort:** S-M · **Topic:** `retire-google-books-rows`
**TODO id:** `F7-09-GB-ROWS`

Start with the shared start block in [README.md](README.md).

## Problem

Since the F7-09 integrations flip (R2, live since v0.233.0) the Google Books daily limits
live on the `google-books` integration instance (`Limits.Daily`). Two old settings remain
and nothing reads them:

- schema rows `modules.books.metadata.google_books_daily_limit` and
  `modules.books.metadata.google_books_background_daily_limit`;
- `config.Config` fields `GoogleBooksDailyLimit` and `GoogleBooksBackgroundDailyLimit`
  (`internal/config/config.go`), and their copies in `internal/books/config.go` and
  `internal/books/configkeys/head_config.go`.

They could not be removed earlier because the M6 cutover read them, and appconfig refuses a
stored row that names no `Config` field.

## Steps

1. Prove nothing reads them: `grep -rn "GoogleBooksDailyLimit\|GoogleBooksBackgroundDailyLimit\|google_books_daily_limit\|google_books_background_daily_limit" --include=*.go .`
   List every hit in the PR and say for each whether it is a declaration, a test, the M6
   cutover reader, or a real reader. If there is a real reader, stop and report.
2. Find out how a retired books setting is removed safely on an existing install, where the
   stored row may still exist. Read `internal/books/configkeys/head_removed_keys.go` (the
   removed-keys list: API PUT refuses them, startup only warns) and the rename table
   (`rename_data.go`, `testdata/rename_table.golden`, `deploy/retired-env-names.txt`).
   Find a past PR that retired a setting: `git log --oneline -S'headRemovedKeys' -- internal/books/configkeys`.
3. Retire both settings the same way that past PR did: remove the fields, add the keys to
   the removed list with a message pointing at the integration instance's daily limit,
   and update goldens and the rename table tests.
4. If the safe path needs a stored-data migration (deleting the rows from existing stores),
   that raises the store level: open the PR **ready but not merged** and say so (HANDOFF
   section 4). If startup only warns on a leftover row, no migration is needed: say which
   it is and why.

## Tests

- `go test ./internal/config/... ./internal/books/... -race`
- A test that a store holding the two old rows still boots (startup warns, doesn't refuse).
- `make lint-deadcode-ratchet`, `go test ./internal/arch/...`

## Done when

Tests pass, TODO item ticked, `changelog.d/` fragment, row checked off.
