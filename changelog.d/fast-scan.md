### Changed

#### Separate library discovery from background processing

Library scans now count new, changed, dirty, unchanged and missing files before
queuing folders for processing. An empty or unreadable library root is flagged
without counting its known files as missing. Manual imports still run inline.
