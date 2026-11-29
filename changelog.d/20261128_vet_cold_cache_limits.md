### Fixed

- CI: `vet-darwin` and `vet-integration` no longer time out on a cold build cache. Their go vet step limit goes from 13 to 17 minutes and the job limit from 15 to 20. The new limits are measured on 2026-11-28. vet-darwin: 52 jobs, no exact cache hit, successful cold steps up to 778 s and restore-key fallbacks up to 819 s, against the old 780 s step limit. vet-integration: 45 of 50 runs cold, at 512-804 s. Both had timed out tonight on #5102, #5101 and #5072. The cache budget in #5100 is the fix for how often the cache is cold.
