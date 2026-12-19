<!-- file: docs/agent-tasks/remove-itunes/TASK-04-drop-itunes-data.md -->
<!-- guid: 8a9c4652-2f8a-4a70-87ba-9e2bf09645d9 -->

# TASK-04: last iTunes code cleanup (stored data is kept)

**Model:** Opus · **Priority:** P3 · **Effort:** M · **Topic:** `itunes-code-cleanup`

**Gate:** TASK-03 deployed.

**Owner (2026-12-19):** "we don't really have to delete itunes stored data in the books
themselves." So nothing stored is deleted: no storage migration step, no store-level
change, no rehearsal needed.

## Keep (stored, untouched)

`BookFile.ITunesPath`, `BookFile.ITunesPersistentID`, `Book.ITunesPersistentID`,
`Book.ITunesImportSource`, external IDs with source `itunes`, the `book_file_pid:`
index and the `itunes:`, `deferred_itunes:` and `itunes_clone_record:` keyspaces. The
fields stay in the structs and JSON so existing rows still load and round-trip.

## Remove (code only)

- Code that still *acts* on those fields after TASK-02/03: iTunes identity in
  `usermerge` and `versionprimary` ranking, the PID conflict refusal in
  `UpsertBookFile` (keep writing the index so it stays consistent, or stop writing it
  and leave existing rows; say which in the PR and why), and UI that shows them as an
  iTunes feature.
- `itunes.clone-into-library` and `relink-missing-to-itunes`, once TASK-01b's census is
  0: retire their kinds through `kindrename`. Keep reading nothing from
  `itunes_clone_record:`; the records stay on disk.
- In `keyfamilies.go`, mark the kept keyspaces as "retained, no longer read" with this
  task file as the owner; do not purge them.

Merge per HANDOFF section 4 (no store level change).
