<!-- file: changelog.d/20261212_fixtures_pr_manual_only.md -->
<!-- guid: 9b4e2c71-6d3a-4f18-a5c9-0e7d1b8f3a26 -->

### Changed

- CI: the Woodpecker fixture pipeline (`.woodpecker/fixtures-pr.yaml`) no
  longer starts on pull requests and no longer runs on U1. It runs only when
  started by hand with `RUN_FIXTURES=1`, on whichever Mac agent has a free
  slot. U1 is often napped or powered off for fan noise, and automatic runs
  queued up behind it.
