<!-- file: changelog.d/2026-12-06-heavy-runner-variable.md -->
<!-- version: 1.0.0 -->
<!-- guid: 7d2e4c1a-9b3f-4e6a-8c05-2f1d6b9a3e47 -->
<!-- last-edited: 2026-12-06 -->

The heavy CI jobs can now run on the falkcorp `ubuntu-8core` larger runner by setting one repository variable, with no workflow edit. Twenty-four jobs that compile or test Go, build the frontend tests, build the Docker image or run the extraction gates now use `runs-on: ${{ vars.HEAVY_RUNNER || 'ubuntu-latest' }}`: in `ci.yml` go-vet-build, vet-darwin, vet-integration, go-test-short-shards, coverage, fixture-tests and frontend-test; `core-ci`; CodeQL `analyze-go`; `e2e`; `docker-image`; the five extraction-gates suites; `unit-lifecycle`; four nightly jobs; `staticcheck` in lint-trial; split-readiness `measure`; and ratchet-lower `lower`. While `HEAVY_RUNNER` is unset every job runs on `ubuntu-latest` exactly as before. Set it to `ubuntu-8core` to move them, and delete it to move them back. Larger runners have no free minutes, so the org Actions budget must be above $0 or jobs sent there are blocked. Light jobs (path filters, gates, guards, cleanups) stay on `ubuntu-latest`.
