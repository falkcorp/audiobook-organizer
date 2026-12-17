### Fixed

#### Track metadata that still needs writing to files

Tag changes now mark books for write-back. A successful full write or a
verified match acknowledges the metadata without moving the edit timestamp.
Partial failures and protected files remain eligible for later processing.
