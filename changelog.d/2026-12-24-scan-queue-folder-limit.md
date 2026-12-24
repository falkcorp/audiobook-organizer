### Added

#### A folder limit for the scan queue

"Process pending scan folders" takes two new start parameters. `max_folders`
stops the whole chain of batches after that many folders, so a large queue can
be tried on a few folders first. `skip_organize` leaves every scanned book where
it is for that chain, without changing the `auto_organize` setting.

### Fixed

#### One folder's scan no longer starts the whole queue

Retrying one pending folder, or scanning one folder for an import, used to go on
to every other folder waiting in the queue, even with the scan schedules off.
Both now process their own folders and stop.

#### Moving a file its records do not name

Renaming a single-file library book used to move the file even when none of the
book's file records named it, so nothing pointed at the file afterwards. Such a
move is now refused (`file_record_mismatch`), unless the book's only record
points at a path that is gone and has exactly the file's size, in which case the
record follows the file.

#### Files renamed from one `_copy` number to another

A library file kept as `name_copy1` beside a different `name` was renamed to
`name_copy2` by the next organize run, and back by the one after. It now keeps
its name.

### Changed

#### Scans no longer rename books that are already organized

With `auto_organize` on, a scan still copies new books into the library and
places library books that were never organized. It no longer moves an organized
book whose title, author or naming pattern now gives another path. The organize
job does that.
