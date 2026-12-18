<!-- file: docs/agent-tasks/finish-2026-12/TASK-05-stable-docker-image.md -->
<!-- guid: 295a9782-48a3-439b-9bac-8295bc2ec236 -->

# TASK-05: a stable promotion publishes the Docker image

**Model:** Opus · **Priority:** P3 · **Effort:** M · **Topic:** `stable-docker-image`
**Depends on:** TASK-04 merged (same workflow file)
**TODO id:** part (2) of "Release tracks (#5306): give the stable promotion what
`release-prod.yml` used to do"

Start with the shared start block in [README.md](README.md).

## Problem

`release-prod.yml` built and pushed a Docker image (`docker-enabled: true`).
`prerelease.yml` builds none (`docker-enabled: false`, `docker` in
`disabled-languages`), and promotions rebuild nothing. So no image has been published since
the release tracks landed.

## Rule

The image must contain **the promoted release's own binary**, downloaded from the GitHub
release assets and checked against the sha256 the channel manifest records. Never rebuild
from source in the promotion: a rebuild is not the binary that held on nightly.

## Steps

1. Read the repo's `Dockerfile`s (`find . -name 'Dockerfile*' -not -path './node_modules/*'`)
   and pick the one `release-prod.yml` used. If it compiles Go, add a small
   `Dockerfile.release` (with a `file`/`guid` header) that copies a prebuilt binary
   into the same runtime base image.
2. Add a job to `release-channels.yml`, after the stable move and after TASK-04's job,
   that downloads the asset named in `stable.json`, verifies sha256, builds that image and
   pushes `ghcr.io/<owner>/<repo>:<tag>` and `:stable`. Use the `GITHUB_TOKEN` with
   `packages: write` on that job only.
3. Pin actions by SHA. Don't change required checks.

## Verify without releasing

- `docker build` the new Dockerfile locally with a binary from `make build`, and run it
  with `--help` to prove the binary starts.
- Unit-test any new script logic.

## Done when

PR ready, **not merged**; Claude verifies on the next stable promotion. Changelog fragment.
