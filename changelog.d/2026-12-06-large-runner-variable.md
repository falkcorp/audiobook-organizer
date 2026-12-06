### Changed

- CI: the four short race shards, the fixture race shards, Go Vet & Build and
  vet-integration now read their runner from the `LARGE_RUNNER` repo variable,
  falling back to `ubuntu-latest`. Set it to `ubuntu-8core` to move them to the
  org's 8-core larger runner (fixes race shard 3 running out of memory); unset
  it to switch back without a PR.
