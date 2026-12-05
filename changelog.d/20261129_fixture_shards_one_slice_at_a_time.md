### Fixed

- CI's race fixture shards (`Fixture Tests (no -short, race)`) now run one heavy test slice at a time: the job sets `FIXTURE_JOBS: 3`, so three test binaries run at once instead of the default four, and the job limit is raised from 35 to 45 minutes to fit. On 2026-11-29, five shard runs on GitHub-hosted runners died with "The runner has received a shutdown signal" while two `-race` slices ran side by side. Memory exhaustion is suspected but not confirmed, so the step now logs the runner's available memory every 30 seconds.
