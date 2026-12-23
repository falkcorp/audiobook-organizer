### Fixed

#### Scan progress says which kind of scan is reading tags

"Reading tags: N files" looked the same for an incremental scan, a weekly full
sweep and a one-folder scan. The line now names the run: "incremental scan",
"full sweep", "folder scan" or "full folder rescan". While queued folders are
being processed it reads "incremental scan" or "full rescan".
