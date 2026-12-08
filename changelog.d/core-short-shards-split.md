### Changed

- CI: the core module's short tests now run in three parallel shards
  (`core/1/3`..`core/3/3`) instead of one. The single core shard was the
  longest job of every pull request (about 42 minutes); the packages are now
  balanced across the three by measured `core/` weights in
  `scripts/ci/short_test_weights.json` (`CORE_SHARDS` in
  `scripts/ci/short_test_shards.py` sets the count).
