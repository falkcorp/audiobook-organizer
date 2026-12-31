### Added

#### Missing files and missing checksums are handled every night

The nightly maintenance window now checks which files are gone and then fills in
checksums that are missing, main versions first, until the window closes. It goes
on the next night. The missing-files check changes nothing when the library disk
looks disconnected or when more than 2,000 files went missing at once.

### Changed

#### Only safe jobs run at night by default

Emptying the trash, purging deleted books, organizing files and the AI duplicate
review are now off until you switch them on. Installations that rely on one of
them need to enable its schedule.
