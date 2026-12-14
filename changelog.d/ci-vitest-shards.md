### Changed

- CI: `Frontend Unit Tests` runs the vitest suite as four shards (`vitest --run --shard=K/4`, jobs `Frontend Unit Tests K/4`) and reports their result under the old name. One job took 12.5 minutes (696 s of tests); the timeout goes back to 15 minutes.

- CI: the `Staticcheck` job keeps staticcheck's own analysis cache between runs (saved by main pushes, restored by pull requests), so unchanged packages are not re-analysed (768 s of a 13-minute job before).
