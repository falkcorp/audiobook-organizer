<!-- file: docs/agent-tasks/remove-itunes/README.md -->
<!-- guid: abad881e-37d1-468f-923d-4b8d9b2dbeb8 -->

# Remove iTunes support: task index

Plan and adversarial review: [`docs/plans/2026-12-remove-itunes.md`](../../plans/2026-12-remove-itunes.md).
Read it first: the order of the phases is what keeps books whose only copy is in
`books/itunes/**` from being lost.

Read [`../HANDOFF.md`](../HANDOFF.md) sections 1 to 5 before any task here. Start each
task with the shared start block in [`../finish-2026-12/README.md`](../finish-2026-12/README.md).

## Rules for every task here

- **Delete no file on disk, and no file under `books/itunes/**`.** These tasks remove code.
- **Don't touch** `internal/plugins/maintenance/itunes_clone_into_library.go`,
  `internal/maintenance/jobs/relink_missing_to_itunes.go`, `BookFile.ITunesPath`,
  `BookFile.ITunesPersistentID`, `Book.ITunesPersistentID` or the `book_file_pid:` index
  before TASK-04. Phase 1 needs them.
- **Don't lift a guard** (anything that skips or holds a book because it is an iTunes book)
  outside TASK-03.
- A removed task kind is retired through `internal/books/kindrename` (`books.retired.<id>`),
  never just deleted: saved runs and schedules name it.
- A removed config key is retired (accepted, ignored, logged once), never just deleted:
  config is fail-closed on unknown keys and prod may still set it.

## Tasks

| Task | Model | Depends on | Can run beside |
| --- | --- | --- | --- |
| [TASK-01](TASK-01-clone-itunes-only-books.md) Clone iTunes-only books into the library on prod, then a disk census | Claude | #5455 deployed | all |
| [TASK-01b](TASK-01b-clone-remaining-itunes-only-books.md) Extend the clone op to the ~1,136 iTunes-only books it skips | Opus | none | 02a-02d |
| [TASK-02a](TASK-02a-retire-itunes-kinds-and-routes.md) Remove the iTunes features in Go: kinds, routes, importer, ITL code | Opus | none | 02b |
| [TASK-02b](TASK-02b-remove-itunes-web-ui.md) Remove the iTunes settings pages and UI bits | Sonnet | none | 02a |
| [TASK-02c](TASK-02c-retire-itunes-config.md) Retire the `itunes.*` config keys | Opus | 02a merged | 02b |
| [TASK-02d](TASK-02d-remove-itunes-tools-and-tests.md) Remove `cmd/itl-*`, `tools/cmd/itunes-group-preview`, iTunes e2e specs and testdata | Haiku | 02a, 02b merged | none |
| [TASK-03](TASK-03-lift-itunes-guards.md) Lift every iTunes guard | Opus | TASK-01b applied, census = 0 at risk | none |
| [TASK-04](TASK-04-drop-itunes-data.md) Drop iTunes fields, indexes, keyspaces and the clone op (store level) | Opus | TASK-03 deployed, owner OK | none |
| TASK-05 Prod-copy rehearsal of TASK-04, then release | Claude | TASK-04 | none |
