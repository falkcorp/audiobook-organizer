### Changed

- Go test shards read top-level test names from the test sources (`go list` picks the files with the shard's build flags) instead of `go test -list`, which compiled every split package under `-race` on every shard before the first test ran: 6 to 9 minutes of each shard (GitHub run 49204167608). A package with an Example function or an unusual test signature still falls back to `go test -list`.
- Core packages are now split by test name like root ones (core/kernel and core/internal/executor each ran whole in one shard).
- Wider fan-out toward every CI job finishing in under 10 minutes: 20 root and 8 core short shards (were 14 and 6), 16 fixture shards (were 12), and fixture packages split at 300 s instead of 600 s.
