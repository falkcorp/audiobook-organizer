### Changed

- `executor.ServiceStager` now lives in the executor's test build (`core/internal/executor/export_test.go`) until its one production caller, F7-09's AI router stager, lands. Code with no production caller does not ship ahead of it; the deadcode ratchet fails a non-test declaration with no non-test caller. The service origin and its admission rule stay in the production build, and the 11 cells that exercise them run unchanged. (F5-18)
