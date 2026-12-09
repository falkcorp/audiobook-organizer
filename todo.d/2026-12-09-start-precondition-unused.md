- [ ] **TODO-START-PRECONDITION-UNUSED** Decide whether to delete the
      registry's `OperationDef.StartPrecondition` machinery
      (`internal/operations/registry/start_precondition.go`, its asks in
      `EnqueueOp` and `RetryInterrupted`, `validateStartPrecondition`,
      `StartRefusedError` and `middleware.RespondEnqueueError`'s 409 arm). Its
      one user was HEAD's diagnostics export, which F8-04a (#5294) moved onto
      core's `core.diagnostics.export`; no definition sets the field now, so the
      machinery is tested but unreachable in production. F8-04a deleted only
      what the deadcode ratchet flagged (`RefuseStart`). Cost of deleting: the
      file, ~40 lines across registry.go and retry.go, and
      `start_precondition_test.go`. Keep it only if a planned definition needs a
      start-time refusal before the registry is retired.
