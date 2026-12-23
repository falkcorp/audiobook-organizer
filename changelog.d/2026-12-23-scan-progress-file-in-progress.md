### Fixed

#### Scan progress names the file in progress

The scan's "Processed: N/M books" line showed the file that had just finished.
A file that hung the scan never finished, so it was never the one shown. The
line now reads "Processed: N/M books (now: file)" and names the book that has
been in progress longest.
