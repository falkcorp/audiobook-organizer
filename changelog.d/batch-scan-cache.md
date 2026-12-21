### Changed

#### Pending library scans load cache entries only for their folders

Each batch looks up files directly inside its claimed folders, including unchanged
siblings. This avoids reading the whole library's file table for each batch and
keeps concurrent library scans using their own cache.
