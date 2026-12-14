### Changed

- Repo Guards runs the Python script tests one process per module, several at once (`scripts/ci/run_unittests_parallel.py`), instead of one serial `unittest discover` (552 s of a 17-minute job).
