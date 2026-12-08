### Fixed

#### Four jobs no longer do harm when re-run after a restart, and now resume instead of being dropped

These jobs were left on "drop on restart" because re-running them after a partial run did damage. Each is now safe to re-run and resumes:

- `dedup.series-normalize` (native `books.dedup.series-normalize`): the renames committed before the books were organized and retagged, and a re-run found nothing left to rename, so a restart after the renames left those files unmoved and their tags stale for good, and could lose the series numbers the renames stripped. The book list and the stripped numbers are now checkpointed before the first rename and the organize position as it goes; a resumed run organizes and retags what is left. Now ResumeRestart / ResumeContinue.
- `dedup.series-merge` (native `books.dedup.series-merge`): a re-run lost the authors of series an interrupted run had already deleted, and journaled a nameless duplicate series-delete undo row and a rename undo row that undid nothing. The authors are checkpointed before the first write, an already-deleted series is not deleted or journaled again, and an applied rename is not repeated. Now ResumeRestart / ResumeContinue.
- `dedup.rebuild-gold-labels` (native `books.dedup.rebuild-gold-labels`): the apply deleted every rule/auto_high_conf label before reinserting a set derived from those same rows, so a kill in between lost labels permanently. It now writes the fresh set first and then deletes only the stale rows (`EmbeddingStore.DeleteLabeledExamplesBySourceExcept`). Now ResumeRequeue / ResumeFromZero.
- `library.transcode` (native `books.library.transcode`): a kill after the output's book row was created made the re-run transcode again for hours and create a second version row for the same file. The re-run now finds the recorded output, skips ffmpeg, adds its file row if missing and finishes the primary hand-off. Now ResumeRequeue / ResumeFromZero.
