### Fixed

- CI: `vet-darwin`, `vet-integration` and `core-ci` no longer time out on a cold build cache. All three limits were measured on 2026-11-28.
  - vet jobs: the go vet step goes from 13 to 17 minutes and the job from 15 to 20. vet-darwin: 52 jobs, no exact cache hit, successful cold steps up to 778 s and restore-key fallbacks up to 819 s, against the old 780 s limit. vet-integration: 45 of 50 runs cold, at 512-804 s.
  - core-ci: `make -C core ci` goes from 40 to 50 minutes and the job from 45 to 60. Over 50 runs there was no exact cache hit and successful cold steps took up to 2379 s, against the old 2400 s limit. Three runs were killed at that limit with every package passing, and two passing runs were cancelled at 45:00 during the cache save, so they saved nothing.
  - The cache budget in #5100 is the fix for how often the cache is cold.
