### Changed

- Listing jobs no longer loads every stored job result for each request: with 20,000 stored runs a page took 531 MB of memory and now takes 59 MB, in half the time.
- The review list keeps its books shared with the in-memory library instead of holding a second full copy of each one.
