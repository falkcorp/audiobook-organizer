<!-- file: docs/agent-tasks/finish-2026-12/TASK-04-changelog-on-release.md -->
<!-- guid: d7f9b818-fb62-4cee-8771-2348be1dc0b5 -->

# TASK-04: releases collect `changelog.d/` into `CHANGELOG.md` again

**Model:** Opus · **Priority:** P2 · **Effort:** M · **Topic:** `release-changelog-collect`
**TODO ids:** `RELEASE-CHANGELOG-UPDATE`, and part (1) of
"Release tracks (#5306): give the stable promotion what `release-prod.yml` used to do"

Start with the shared start block in [README.md](README.md).

## Problem

`CHANGELOG.md` has not been updated by a release since R2. The notes for R2, R3 and R4 were
collected by hand (PR #5393). Since issue #5306 every build is a plain-version prerelease
made by `.github/workflows/prerelease.yml` (bleeding-edge), and nightly and stable are
promotions by `.github/workflows/release-channels.yml` that rebuild nothing. The old
`release-prod.yml` ran `scriv collect` through github-common's `reusable-release.yml`
(`changelog-collect`, pushing as the CI bot app from the main-only `ci-bot` environment).
Nothing in the new flow does that.

## Decide first (write the answer at the top of the PR description)

Which event should fold `changelog.d/` into `CHANGELOG.md`?

- **Each prerelease build** folds the fragments into a version section. Cheap, but there
  are several builds a day, and the stable channel's notes then span many sections.
- **The stable promotion** folds every fragment since the last stable into one section
  named for the promoted tag. One section per stable release, which is what a reader wants.
  But the fragments on `main` at promotion time include commits newer than the promoted
  tag: collect only the fragments that exist **at the promoted tag's commit**.

Recommendation: the stable promotion, collecting at the promoted tag's tree. If you pick
otherwise, explain why.

## Steps

1. Read `release-channels.yml`, `.github/workflows/scripts/release_channels.py`,
   `changelog.d/README.md` and `changelog.d/scriv.ini`, and the `collect-changelog` job of
   github-common's `reusable-release.yml` at the SHA pinned in `prerelease.yml` (read it
   on GitHub; github-common is a separate public repo).
2. Add a job to `release-channels.yml` that runs only when the stable channel moved
   (`steps.move.outputs.changed == 'true'` on the stable path). It checks out `main`, runs
   `scriv collect --version <tag>` restricted to the fragments present at the tag's
   commit, and opens a PR (or pushes, if the `ci-bot` app is allowed to push to `main`;
   find out from how `release-prod.yml` did it) titled `docs(changelog): collect <tag>`.
3. Pin every action by SHA (repo rule). No new secrets.
4. Do not change which checks are required, and do not touch `release-prod.yml` beyond a
   comment that points at the new job.

## Verify without releasing

You may not cut a release or dispatch a release workflow (HANDOFF section 5). Instead:

- Unit-test any new Python in `.github/workflows/scripts/` next to
  `test_release_channels.py` (`python3 -m pytest .github/workflows/scripts/`).
- `actionlint` the workflow if it is installed.
- Run the collect command locally against a scratch clone at a real tag
  (`git worktree add /tmp/x v0.235.19`), and paste the resulting section into the PR.

## Done when

- PR open and **ready, not merged**: say in the PR that Claude verifies it on the next
  stable promotion. Leave the row unchecked until then.
