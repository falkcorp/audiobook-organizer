### Changed

#### The architecture tests run more than twice as fast

The slowest single test in core type-checked every package once per build
configuration, ten times over. It now does so once per configuration that really
builds different files (306 s to 29 s from a cold cache). The guards in
`internal/arch` parse only the files that spell the name they look for, which takes
the package from about 500 s to 200 s. The CI shard weights follow. No test was
removed or skipped.
