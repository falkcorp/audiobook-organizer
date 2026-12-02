- [ ] **W6-B3A-COREQ** B3-a: fill ABO's `app.Options.RouteCoRequirements` with
      `AllOf(books:integrations.manage)` (a list of `httpapi.CoRequirement`
      entries, `Route` plus `Need`) for the six integrationhttp manage routes
      (`createIntegrationInstance`, `updateIntegrationInstance`,
      `deleteIntegrationInstance`, `testIntegration`, `testIntegrationInstance`,
      `releaseIntegrationInstanceHold`), and a per-value entry
      `{Route: "getIntegrationInstanceHealth", Param: "kind", Value:
      "download", Need: AllOf(books:integrations.manage)}` for the download kind
      of the health route (its own requirement is `core:integrations.read`; the
      other kinds stay as they are), plus the download test route if #5084's
      table says so, per 05-rbac section 6.1 and `internal/books/atoms.go`. The core mechanism shipped with an empty ABO
      list, and `integrationhttp` is not mounted by the kernel yet, so these routes
      are not served at all until it is; when it is, they admit on
      `core:integrations.manage` alone until the entries land. The list must be passed from every `app.Options` ABO builds (a
      non-empty list refuses boot without identity boot and a catalog).
      The `app.Options` hunk overlaps the F5-18 flip-r2/r3, F6-03 flip and F4-08
      branches (only F4-08 is on main; the f5-18-flip-r3 diff also touches
      `core/app/app.go`, `core/app/options.go`, `core/kernel/kernel.go` and
      `core/kernel/boot.go`, which this change edits too). This change also
      removes the exported `Kernel.StartTasks`; open flip branches that call it
      (`coretest/harness.go`, and the test files `core_kinds_test.go`,
      `module_tasks_test.go`, `ops_series_test.go`, `core_kinds_start_test.go`)
      break on rebase: the fix is mechanical, `StartTasks` becomes `startTasks`.
