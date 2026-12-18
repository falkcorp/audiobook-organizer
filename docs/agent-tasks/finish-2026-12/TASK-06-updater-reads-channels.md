<!-- file: docs/agent-tasks/finish-2026-12/TASK-06-updater-reads-channels.md -->
<!-- guid: 50032469-420b-4394-88af-99f27533802f -->

# TASK-06: core's updater follows the release channel manifests

**Model:** Opus · **Priority:** P3 · **Effort:** M · **Topic:** `updater-channel-manifests`
**TODO id:** "Release tracks (#5306): the core updater reads the channel manifests"

Start with the shared start block in [README.md](README.md).

## Background

Since issue #5306 there are three tracks. `release-channels.yml` keeps one JSON manifest per
channel on the `release-channels` branch: `bleeding-edge.json`, `nightly.json`,
`stable.json`, plus `history.jsonl`. Each manifest has `schema`, `channel`, `version`, `tag`,
`commit`, `prerelease`, `published_at`, `promoted_at`, `release_url` and `assets[]` with
`name`, `size`, `sha256`, `url`. Read one with
`git show origin/release-channels:nightly.json`.

Core's updater (`core/updater/`) still knows only two channels, `stable` and `prerelease`
(`core/updater/types.go`), and asks GitHub releases for the newest release of a channel
(`core/updater/github/github.go`).

## Goal

- `core.updater.channel` accepts `bleeding-edge`, `nightly`, `stable` (default `stable`).
  `prerelease` and HEAD's `develop` still load and map to `bleeding-edge`, and the updater
  logs that mapping once at boot.
- The updater reads `<channel>.json` from a configured manifest base URL and takes the
  release tag, asset name and sha256 from it. The sha256 check is mandatory: an asset whose
  digest doesn't match is refused, and the update does not apply.
- **`core/` is becoming its own repo (mediacore):** the manifest URL is configuration
  (`core.updater.channel_manifest_url` or similar, empty = keep today's GitHub releases
  source), never a hard-coded audiobook-organizer URL. Books sets its own URL in its
  module defaults.

## Steps

1. Read `docs/specs/platform-core/05-updater.md` sections 5U.12 and 5U.13 and the config
   table. Update them first (spec before code), in the same PR.
2. Add a `manifest` `Source` in `core/updater/` beside `github/` that implements the same
   interface (`Latest`, `Open`). Keep the github source for an empty URL.
3. Config: add the key in the core updater's config section declaration (grep
   `core.updater.channel` under `core/`), with its doc line, and run
   `make -C core coredoc` (the coredoc gate fails otherwise).
4. Books: set the manifest URL to the raw URL of this repo's `release-channels` branch in
   books' module config defaults.

## Do not edit

- `.github/workflows/release-channels.yml` and its script (TASK-04 and TASK-05).
- The apply/rollback path in `core/updater/apply.go` beyond what the new source needs.

## Tests

- Unit tests for the manifest source: good manifest, digest mismatch refused, unknown
  `schema` refused, 404 maps to `ErrReleaseNotFound`, the `prerelease`/`develop` mapping.
  Use `httptest`; no network.
- `make -C core ci-gates` (core changed), `go test ./core/updater/...`.

## Done when

Gates pass, spec updated, `changelog.d/` fragment, row checked off. This changes how prod
picks updates, so leave it **ready, not merged**, and say so in the PR.
