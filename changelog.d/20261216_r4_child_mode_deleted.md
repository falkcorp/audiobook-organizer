### Removed

#### Operation child mode and the `Isolate` flag (R4)

The operation-runner child mode is gone: `--operation-runner`, `cmd.RunOperationRunner`, the registry's subprocess runner (`internal/operations/registry/subprocess.go`, `IsChildMode`, `RunChildMode`, `ChildEnvFunc`, the `UOS_*` environment) and `OperationDef.Isolate`. Since the R3 upgrade floor every store has its identity cutover done, so the child refused every run, and no operation set `Isolate: true`. Every op now runs in process; the default timeout is 120 minutes for all of them.

Also removed with it, because only the child reached them: `store.InitializeStoreWith`, `store.ValidateDatabaseType`, `StandaloneOptions.Admit`, `database.DisableHNSWCleanStopClaim`, `HNSWEmbeddingStore.ImportCountChecked`, the child branch of the HNSW snapshot import and of the scan-apply claim wiring, and `cmd`'s `resolveChildPaths`. `books.StandaloneOptions` and `books.StandaloneSpec` are now `StandaloneOptionsForTest` and `StandaloneSpecForTest`: only tests open a flipped store that way.

`/api/v1/op-defs` no longer returns an `isolate` field, the "operation started" log line no longer carries `isolated`, and "operation finished" no longer carries `subprocess`. Old `opv2:def:` rows that still hold `Isolate` decode as before (the extra JSON field is ignored).
