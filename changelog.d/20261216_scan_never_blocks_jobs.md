### Fixed

- A running library scan no longer holds every other job in the queue. Since the tasks cutover, the scan, full sweep and folder auto-scan declared that they write every book, file, author and series table, so the job runner deferred anything else that touched a book for the hours a scan ran. They now claim only a scan-specific slot (scans still run one at a time) and coordinate with other jobs per book, the way the old scheduler ran them.
