### Added

- Eight grouped fix operations, `books.fix.<group>` (authors, titles, series,
  duplicates, versions, files, metadata, indexes). A preview run ("Check") previews
  every member; a live run ("Fix") runs the default members in order, skipping the ones
  that merge or remove books, cost AI or network money, or rewrite audio files unless
  they are ticked (`{"members": [...]}`). Repairs-lane fixers only plan inside a group;
  their rows wait for approval. One member failing does not stop the rest, and a run
  survives a restart. `GET /api/v1/maintenance/fix-groups` lists the groups.
