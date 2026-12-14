<!-- file: docs/process/release-tracks.md -->
<!-- guid: e80c0a8c-32b8-484a-8548-752822a96e35 -->

# Release tracks

Owner decisions: issue #5306 (2026-12-11), plain versions with no RC tags (2026-12-13).

There are three tracks, all built from **one build per commit**. Nothing is rebuilt to move a build to
another track: a track is a pointer to a published release.

| Track | What it points at | GitHub shows it as | Moved by |
| --- | --- | --- | --- |
| **bleeding-edge** | Every build. Each push to `main` publishes the next plain version (`v0.232.N`) | Pre-release | `prerelease.yml`, right after the release |
| **nightly** | The newest release whose commit a green Nightly Full CI run covers. A red night changes nothing | Pre-release, with a "**Channel: nightly**" line at the top of its notes | `release-channels.yml`, when Nightly Full CI completes green on `main` |
| **stable** | The newest nightly that has held for `STABLE_PROMOTE_DAYS` days (repo variable, default 3) with none of its commits reverted on `main` since | Full release, marked **Latest** | `release-channels.yml`, daily at 15:00 UTC, or by hand |

So the GitHub prerelease flag always tells people the truth: only a build that has been through nightly
and the hold period is shown as a full release.

## Manifests

Each track has a manifest on the `release-channels` branch: `bleeding-edge.json`, `nightly.json`,
`stable.json`, plus `history.jsonl` with one line per promotion (the audit log the stable rule reads).
A manifest names the release's version, tag, commit and every asset with its size, sha256 digest and
URL, for example:

```
https://raw.githubusercontent.com/falkcorp/audiobook-organizer/release-channels/stable.json
```

Consumers pick the asset by name from the manifest instead of constructing one. The shape follows
05-updater's deferred `ReleaseManifest`, so a signature can be added later.
`.github/workflows/scripts/release_channels.py` holds every rule, tested by `test_release_channels.py`.

## By hand

Promote a version to stable now, skipping the hold: Actions › Release Channels › Run workflow,
channel `stable`, tag `vX.Y.Z`. A channel never moves backwards, and a draft is refused.
`RELEASE_FREEZE` (repo variable) stops stable promotion, as it stopped the old stable cut.

## What changed

- Before 2026-12-13 every push minted `vX.Y.Z-rc.N` and a draft `vX.Y.Z` beside it, and every 10 RCs
  `release-prod.yml` **rebuilt** the commit as a stable release. The RC counter is gone.
- `release-prod.yml` still exists for an emergency rebuild, but it is no longer the stable path.
  It also used to run the scriv changelog collection and build the Docker image; both still need a
  home on promotion (see `TODO.md`).
