### Changed

- CI: the core module's short tests now run in three parallel shards
  (`core/1/3`..`core/3/3`) instead of one. The single core shard was the
  longest job of every pull request (about 42 minutes); the packages are now
  balanced across the three by measured `core/` weights in
  `scripts/ci/short_test_weights.json` (`CORE_SHARDS` in
  `scripts/ci/short_test_shards.py` sets the count).
- CI: core's short suite runs once per pull request instead of twice. The core
  shards now write coverage profiles, ci.yml's `Coverage Floor (PR gate)` job
  checks core's floor from them, and `core-ci` runs `make -C core ci-gates`
  (every core gate except the short suite and its floor) instead of
  `make -C core ci`.
- CI: pull requests run the fixture suite on U1 through Woodpecker
  (`.woodpecker/fixtures-pr.yaml`) instead of six GitHub-hosted jobs. Set the
  repository variable `FIXTURES_ON_GITHUB=true` to run them on GitHub again.
