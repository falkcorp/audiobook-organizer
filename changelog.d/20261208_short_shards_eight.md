### Changed

- CI: the short Go test suite runs as 8 root shards with a 15 GB peak-memory budget per shard (was 6 shards at 20 GB). Six-shard plans packed 19.6 GB of measured peaks onto a 16 GB runner, and the shard lost its runner to memory exhaustion repeatedly on PRs and on main. No six-shard plan fits under 17 GB; eight fit under 15 GB and also cut the estimated longest shard from about 48 to about 36 minutes.
