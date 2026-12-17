### Added

#### Refresh expired metadata candidates overnight

A separate 2 a.m. job refreshes expired candidates with the existing background
provider limits. Missed starts are skipped to avoid replacing reviews on a
daytime restart. Metadata upgrades use the configured bulk-apply ceiling
instead of stopping at 200 books.
