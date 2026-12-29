### Added

- **Chapters from Audible for books that show as one long chapter.** A new job,
  "Fill chapters from Audible's chapter lists" (`books.maintenance.chapters-provider`),
  looks up a single-file book by its ASIN, uses the list only when its recording
  is as long as the file, checks it against the narration on the whisper worker,
  and stores it when the narrator announces the chapters where the list says. A
  list of another edition is refused and shown in the chapter review queue.
  Preview reports how every list fits without writing anything, and a fill can
  be undone per book. (#5916)
