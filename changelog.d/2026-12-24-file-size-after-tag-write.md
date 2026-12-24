### Fixed

- Writing tags, a cover or a remux to an audio file now records the file's new size on its record and in the book's total. The size used to stay at the old value until the next library scan, so the scan read the file again as if it had been replaced, and two copies of one file could be told apart by a size that was out of date.
