### Fixed

- The library scan stopped re-queueing unchanged audiobooks. Books made of
  three or more files never got the per-file "already scanned" marks the scan
  checks, so every scan treated all their files as new and queued them again
  (one scan on 2026-12-20 put ~298k unchanged files back in the queue). Each
  file is now marked once the scan has processed it.
- A multi-file book is no longer flagged "needs rescan" just because its
  folder's date changed (a cover saved or a tag write-back's rename touches the
  folder). Only its audio files' own dates count. About 40,600 books were
  flagged on prod, which pulled their folders into every scan.
