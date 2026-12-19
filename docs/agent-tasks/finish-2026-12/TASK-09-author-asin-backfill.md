<!-- file: docs/agent-tasks/finish-2026-12/TASK-09-author-asin-backfill.md -->
<!-- guid: 4cc6bae2-8d0e-4cd6-8b05-295d27341486 -->

# TASK-09: backfill Audible author ids onto author records

**Model:** Sonnet · **Priority:** P1 · **Effort:** M · **Topic:** `author-asin-backfill`

Start with the shared start block in [README.md](README.md).

## Owner's ask (2026-12-19)

Store Audible's author id (the contributor ASIN) on the author record, fill it in from
cached Audible data with a backfill (dry run first), and match credits by it before names
and aliases.

## What already exists (verify on `main`)

The store and the matching landed first (PR "feat(authors): match credits by Audible
author ASIN"). Read these before writing anything:

- `internal/books/store/pebble_store_author_asin.go`: `Author.ASINs`, the `author_asin:`
  index, `FindAuthorByASIN`, `AddAuthorASIN`. Read its file comment: one ASIN names one
  author (`ErrAuthorASINTaken`), one author may hold several, a merge keeps the index on
  the merged-away id and the tombstone resolves it, `ErrAuthorNotLive` for a merged or
  deleted id.
- `internal/metafetch/service_apply.go` `resolveListedAuthors`: the apply already looks a
  credit up by ASIN first. It **never** attaches an ASIN; that is this task's job.
- The cached evidence: `database.CatalogAuthorState` (`internal/books/store/catalog_entry_store.go`),
  one per harvested author name, read with `CatalogStore.GetAuthorState(catalog.HarvestKey(name))`.
  Its `AuthorASINs` are the author ASINs Audible printed on the products of **owned**
  ASIN-tagged books whose author name folds to this name (`catalog.ResolveAuthorASINs`);
  `Conflict` is true when there was more than one.

## What to build

A native task kind `books.maintenance.author-asin-backfill` (Title "Attach Audible author
ids to authors"), shaped like `internal/plugins/metafetch/genre_backfill.go` and its kind
in `kinds.go` (preview vs live, params, result, help text, resume cursor, ConcurrencyKey).
Put it with the other author repairs in `internal/plugins/maintenance/` (next to
`combined_author_fixer.go`) unless the plugin layout says otherwise. It makes **no
network calls**: everything it reads is already stored.

For every live author (`GetAllAuthors`, skipping rows whose `ID` differs from the id asked,
i.e. tombstoned):

1. Collect candidate ASINs from the catalog state of the author's name and of each of its
   aliases (`GetAuthorAliases`; a pen name has its own Audible page). Skip a state with
   `Conflict` or with more than one ASIN: a name two Audible people share is not evidence.
   Skip junk authors (`authorcredit.JunkCredits`, the Unknown Author placeholder).
2. Group the whole run's candidates by ASIN **before writing anything**. An ASIN claimed by
   two or more live authors is not written to any of them: list it in the result as
   `shared` with both ids and names (they are probably one person: a merge for the owner).
3. Live mode: `AddAuthorASIN(id, asin)` for the rest. `ErrAuthorASINTaken` (held by an
   author not in this run's candidates) goes to `shared` too; `ErrAuthorNotLive` (merged
   during the run) is a skip. Never overwrite or remove an ASIN.
4. Preview mode writes nothing and returns the same lists: `would_add` (author id, name,
   ASIN, which name or alias it came from), `shared`, `skipped_conflict` counts, totals.
   Cap each list (genre backfill's `SampleCap` pattern) and keep the totals exact.

Concurrency (CLAUDE.md "Concurrency"): the per-author work is point reads only, so a plain
loop is fine for ~10k authors; say so in a comment. If you add a worker pool, the writes in
step 3 must still come after step 2's grouping.

### The write goes through the gate

`AddAuthorASIN` is a new store write. Add it to the writer row tables
(`internal/books/writer/rows.go`, resource `ops.ResAuthors`) and give the kind a typed
writer the way `genreBackfillWriter` does, so it runs inside the fence. Do not call the
`*PebbleStore` directly from the kind. Declare `books.authors` in the kind's resources.
`NotWhile` the catalog harvest (`books.catalog.harvest-authors`), which writes the states
being read, and the author merge kinds.

Undo: the change is additive and `AddAuthorASIN` is the only writer. Record each written
(author id, ASIN) in the result so a person can see what changed. Do not add a revert in
this task; say so in the help text.

### Do not touch

- `internal/plugins/maintenance/credits_backfill*.go` and `maintenance.credits-backfill`:
  that job is being run on production separately.
- The apply path (`resolveListedAuthors`): it stays read-only for ASINs.

## Tests

- Unit tests over a real in-memory `PebbleStore` + `CatalogStore`: one author with one
  ASIN (written), a pen-name alias with its own ASIN (both on the author), a conflicted state
  (skipped), two authors with the same ASIN (`shared`, neither written), an ASIN already
  held by a third author (`shared`), preview writes nothing, live run twice is a no-op the
  second time, a merged-away author is skipped.
- The kind's registration tests in `internal/plugins/maintenance` (kind lists, help text,
  ledger kinds, `internal/books/task_ledger_kinds.go`, `kindrename` map if your kind needs
  one). Run `go test ./internal/plugins/maintenance/ ./internal/books/...` and `make ci`.

## After merge (Claude, not the outside AI)

Run it on production in preview, show the owner the `would_add` and `shared` counts, then
live. The `shared` list is the owner's merge list.
