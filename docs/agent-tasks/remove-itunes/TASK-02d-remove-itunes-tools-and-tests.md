<!-- file: docs/agent-tasks/remove-itunes/TASK-02d-remove-itunes-tools-and-tests.md -->
<!-- guid: d346074a-4873-4bc1-8a92-90afb819e1fd -->

# TASK-02d: remove iTunes tools, e2e specs and testdata

**Model:** Haiku · **Priority:** P3 · **Effort:** S · **Topic:** `remove-itunes-tools`

After 02a and 02b merge, delete: `cmd/itl-audit-encoding`, `cmd/itl-check`,
`cmd/itl-diff`, `tools/cmd/itunes-group-preview`, `tests/e2e/itunes-import.spec.ts`,
`tests/e2e/itunes-bidirectional-sync.spec.ts`, `testdata/itunes/` and any Makefile or
workflow target that builds them (`grep -rn 'itl-\|itunes' Makefile .github/workflows`).
`internal/testutil/itunes_helpers.go` goes only if nothing still imports it. `make ci`
must pass.
