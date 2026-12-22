### Changed

- The app needs much less memory once the library is loaded. In a synthetic test
  the in-memory copy of one file record went from 4,807 to 2,702 bytes, which is
  about 1.7 GB for a library of 822,750 file records. The index library no longer
  gives every entry a notification channel nothing used, each file's tags are
  stored as one block instead of a table, and file records leave out the
  fingerprint fields they never held. Stored data and API responses are unchanged.
