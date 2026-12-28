### Removed

- The old job engine's typed half: its adapter for typed job definitions, chunked batch
  runner, chunk ledger, test hooks and "finish without resuming" path. Nothing had
  registered a job through it since jobs moved to the platform core, which has its own
  versions of all of these. No behavior changes.
