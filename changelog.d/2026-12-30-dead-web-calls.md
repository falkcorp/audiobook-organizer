### Fixed

- "Unlink" on a book's versions works. The server had no address for it, so every click failed. The unlinked book is listed on its own again, and the versions left behind always keep a primary.
- "Scan for SHA Duplicates" and "Scan for Metadata Hash Duplicates" on the Maintenance tab work again. They run as background jobs, list the 100 largest groups and store their result.
