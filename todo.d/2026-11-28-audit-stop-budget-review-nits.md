- [ ] **AUDIT-STOP-BUDGET-REVIEW-NITS** Small findings from the independent review of the audit
      stop budget (core/audit `async.go`, core/kernel `tasks.go` and `audit.go`), left unfixed
      on purpose when the review's blocking items landed. None gates the deploy.
      N1: a store that was never started drops its queue silently at `Shutdown`: no ERROR log.
      N2: a refused post-stop `Emit` is counted as build-refused.
      N3: concurrent `Shutdown` calls (what the second caller gets, which context's deadline
      bounds the stop).
      N4: stale docs still saying the audit drain is "bounded 5 s":
      `docs/agent-tasks/platform-core/seams.d/F2-16.md:33`, `seams.d/F2-07.md:19` and
      `F2-07-audit-store-action-table.md:102`.
      N5: the stop-order test (`core/kernel/stoporder_test.go`) lost the assertion that the
      tasks' context gets the whole deadline.
      N7: wording: "remaining budget" and "never less than the 3 s" where the audit grant is
      described.
