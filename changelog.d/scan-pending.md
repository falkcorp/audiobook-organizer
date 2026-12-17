### Added

#### Separate storage for folders awaiting a detailed scan

The scan queue records new and changed files by folder, keeps concurrent jobs
from claiming the same folder, and releases abandoned claims for a later run.
Pending files stay outside the book catalog.
