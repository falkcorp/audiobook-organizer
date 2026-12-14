### Changed

- CI: `Frontend Unit Tests` runs the vitest suite as four shards (`vitest --run --shard=K/4`, jobs `Frontend Unit Tests K/4`) and reports their result under the old name. One job took 12.5 minutes (696 s of tests); the timeout goes back to 15 minutes.
