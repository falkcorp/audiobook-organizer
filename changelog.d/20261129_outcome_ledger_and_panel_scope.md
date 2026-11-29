### Fixed

- `FileEventTagsWritten` was never emitted in production: no caller set `WriteTagsSafeOptions.Provenance`, so the per-file tag-write event was never recorded for a real write. Every metadata tag write now carries its provenance, so the event is recorded, and a failed write appends `tag_write_failed` with the reason.
- A single metadata apply with `write_back=false` no longer writes tags to the audio files.
- The metadata review panel counts now use the same scope as the Library (primary versions, no trash, no quarantine). Candidates for books outside that scope are no longer mixed into the counts; they have their own clickable "outside library view" chip and nothing is deleted. Every count is still clickable and lists exactly the books it counts.

### Added

- A per-book outcome ledger (`internal/outcomes`) records the result of each pipeline stage for each book: candidate apply (including certainty-gate refusals and their reason), tag write, cover embed, read-back check after write, and rename. Recent rows are kept for 30 days or the last 20 per book and stage, whichever keeps more (both configurable); older rows are never dropped but folded into one compressed archive record per book and stage. The ledger is separate from the undo journal.
- `GET /api/v1/audiobooks/:id/outcomes` serves a book's latest outcome per stage, its recent failures and its archive summaries; `?archived=<stage>` loads the folded older rows.
- The book page has an Outcomes tab (History / last failures) with a "Show older (N)" control, deep-linked as `?tab=history&stage=<stage>`.
- The metadata review panel has "search failed", "apply failed" and "file write failed" chips, and the chip filter is mirrored to the address bar as `?chip=`.
- The outcome ledger scrubs failure text before it is stored (directories reduced to file base names, the library root shown as `<library>`, URLs and host addresses removed, control characters dropped, length capped), and `GET /audiobooks/:id/outcomes` returns the failure text, op id and file id only to callers holding `settings.manage`; a `library.view` key (a guest or phone key) sees stage, result, reason and time.
