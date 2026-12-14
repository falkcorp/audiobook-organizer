### Changed

- Fixture slices run with `-v` and print a `::testtime::<pkg>::<test>=<seconds>` line per passing top-level test; a passing slice's log shows only its per-test result lines and summary. A split package whose tests are listed in `scripts/ci/fixture_test_timings.json` is cut by those times (longest first, into the lightest slice) instead of by name hash, which let a few long tests share one slice (internal/books#2/14 ran 817 s beside 60 s slices).
- Repo Guards runs the Python script tests one process per module, several at once (`scripts/ci/run_unittests_parallel.py`), instead of one serial `unittest discover` (552 s of a 17-minute job).
