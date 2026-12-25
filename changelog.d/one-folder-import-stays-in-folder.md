### Fixed

#### Importing or scanning one folder stays in that folder

A manual import or a scan of one folder also took in every folder that held a
book flagged for a rescan. One import of a single folder was working through
12,150 folders when it was stopped. It now reads only the folder it was given,
and the check at the end that sets aside books whose scans keep failing looks
only at that folder too. Library scans still pick up the flagged books.
