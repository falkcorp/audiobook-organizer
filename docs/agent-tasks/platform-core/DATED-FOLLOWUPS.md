<!-- file: docs/agent-tasks/platform-core/DATED-FOLLOWUPS.md -->
<!-- version: 1.0.0 -->
<!-- guid: 23aa37f0-19e5-4ccb-945e-d0cc43e76e3a -->
<!-- last-edited: 2026-11-28 -->

# Dated follow-ups (platform core)

Follow-ups that carry a deadline, read by people. Nothing enforces a date here: no test or CI check reads the
clock for these (a date-gated test turns every run of its package red on the day, with no commit to blame, and
auto-revert would revert an innocent tip). Add a row when a PR leaves work with a due date; delete it when the
work lands.

| ID | Due | What | Where |
|---|---|---|---|
| AUDIT-POST-STOP-EMITS-DURABLE | 2026-12-12 | Audit events that arrive after the audit writer stopped reach no record today (counted in `audit_dropped_total` and logged once by Run's stop). Pick a design (the writer stops last, or a final persisted count before storage closes) and make them durable. Does not gate the deploy. | `todo.d/2026-11-28-audit-post-stop-emits-durable.md` (folded into `TODO.md` once assembled) |
