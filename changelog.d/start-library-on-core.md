### Changed

- Library scans started by the folder watcher or after an organize, folder scans and organizes after an import, reconcile, the OpenLibrary downloads and the changes queued behind a scan start on the new job system directly instead of through the old one.

### Removed

- The start-up code that queued the one-time repairs on the old job system. The new system's schedules have started them since the switch.
