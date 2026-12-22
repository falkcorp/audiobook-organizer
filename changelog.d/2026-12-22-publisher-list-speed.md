### Changed

- The publisher duplicates list and publisher merges find their books in the in-memory index instead of reading every book row from disk. On a copy of the production library an uncached list took 10 to 43 seconds.
