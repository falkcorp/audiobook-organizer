### Changed

- CI: pull requests run the fixture suite (`Fixture Tests (no -short, race)`) on GitHub-hosted runners again by default. The plan's included Actions minutes cover it, and U1's nightly pause had been holding PR fixture results until morning. Woodpecker's `fixtures-pr` on U1 is now a manual, extra-capacity pipeline. Setting the repository variable `FIXTURES_ON_GITHUB` to `false` sends PRs back to U1.
- CI: staticcheck (`make staticcheck`) is a ci.yml job on GitHub-hosted runners for every pull request that touches Go. Woodpecker's `checks-lint` on U0 is manual-only.
- CI fans out to about 32 GitHub-hosted test jobs: 14 root shards, 6 core shards and 12 fixture shards (were 8, 4 and 7).
- On a stacked pull request, only the top of the stack runs the Go and web jobs; lower layers skip them, since the top's run covers their commits.
