<!-- file: docs/agent-tasks/remove-itunes/TASK-04-drop-itunes-data.md -->
<!-- guid: 8a9c4652-2f8a-4a70-87ba-9e2bf09645d9 -->

# TASK-04: drop iTunes fields, indexes and keyspaces

**Model:** Opus · **Priority:** P3 · **Effort:** L · **Topic:** `drop-itunes-data`

**Gate:** TASK-03 deployed, and the owner's OK (this deletes stored data). **Leave the PR
unmerged** (it raises the store level; HANDOFF section 4).

Remove `BookFile.ITunesPath`, `BookFile.ITunesPersistentID`, `Book.ITunesPersistentID`,
`Book.ITunesImportSource`, the `book_file_pid:` index, the `itunes:` and
`deferred_itunes:` keyspaces, external IDs with source `itunes`, the PID conflict check
in `UpsertBookFile`, iTunes identity in `usermerge` and `versionprimary`, and finally
`itunes.clone-into-library` (+ its `itunes_clone_record:` prefs) and
`relink-missing-to-itunes` (retire their kinds). One storage migration step clears the
rows; list each prefix's fate in `keyfamilies.go`. Add the step to the crash matrix the
way earlier steps did. Claude runs the prod-copy rehearsal (TASK-05) before release.
