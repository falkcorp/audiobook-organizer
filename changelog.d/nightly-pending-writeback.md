### Added

#### Retry pending audiobook metadata writes overnight

During nightly maintenance, the organizer writes changed metadata to up to
2,000 books by default. Set `modules.books.review.pending_write_back_limit`
to adjust the cap. The job follows the library rename setting and logs each
failed book so it can be investigated and retried on a later night.
