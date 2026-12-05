CI: cut runner load on GitHub Actions, the main cause of 35-45 minute merge-queue waits.

- The merge queue now reads each entry's own diff (`merge_group.base_sha...head_sha`) in ci.yml, extraction-gates.yml and docker-image.yml, as unit-lifecycle.yml already did. A docs-only entry skips every Go and web job, and a Go-only entry skips the web jobs, the same as its pull request run. Until now the queue failed open and ran all ~30 jobs per entry, for up to four entries at a time.
- e2e.yml, core-ci.yml and whisper-windows.yml apply their pull request `paths:` to merge-queue entries through a small `changes` job. The queue ignores `paths:`, so they used to run on every entry.
- security.yml no longer runs a second, autobuilt CodeQL for go, javascript and actions. codeql.yml already runs all three with the real build and the sanitizer pack, and both uploaded under the same categories, so they overwrote each other's results. npm audit still runs nightly in vulnerability-scan.yml.
- Docs-only pull requests skip CodeQL, Security, Binary Smoke and Lint Trial. None of them is a required check. Whisper Windows runs only when the Whisper worker's files change.
- Lint Trial no longer runs in the merge queue: Woodpecker's `checks-lint`, the job it is compared with, never runs there.
- docs/ci/woodpecker.md: U1's planned nightly power-off (not applied yet) must pause the agent and wait for it to go idle first, or it will kill a running `test-native-taglib`.
