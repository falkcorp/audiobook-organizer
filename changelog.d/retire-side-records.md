### Changed

- Per-book results, saved job progress and job summaries from older runs now live in the same place as every other job record. A one-time upgrade step moves them when the new version first starts (store level 5), including the per-book results imported from the original job system, and then the old storage is closed for good.
- Bulk-fetch and review screens read results from that one place only. Old-format results larger than 64 KiB (rare) are dropped during the move and counted in the log.
