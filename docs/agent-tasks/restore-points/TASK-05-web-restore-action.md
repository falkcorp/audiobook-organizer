<!-- file: docs/agent-tasks/restore-points/TASK-05-web-restore-action.md -->
<!-- guid: fb7a0891-5af5-4986-93cb-c1ee1a038a81 -->

# TASK-05: web "Restore to before this run" action

**Model:** Sonnet · **Priority:** P2 · **Effort:** S · **Topic:** `restore-points-web`
**Depends on:** TASK-04's routes (stub the client against the shapes in TASK-04 until it merges).

## Build

1. On a run's detail in Activity (and the bell entry) show "Restore database to before this
   run (taken HH:MM)" when the result has `restore_offer`.
2. The dialog loads `GET /api/v1/restore-offers/:id` (admin; the run id) and shows: when the point was taken; the other runs it
   also undoes; whether file moves get reverted first. The user types the run id to confirm.
3. On submit, show "Restoring, the server will restart" and let the shell's reconnect handle
   the restart. Show file-revert failures from the route as a list; no restart happened.
4. Use the existing API client patterns in `web/src/services/`; no new fetch wrapper.

## Tests

Vitest for the dialog states (loading, preview with other runs, typed confirm, failure list).
`make web-deps` first, then `cd web && npx vitest run <your spec>`.

## Done when

Tests pass, `changelog.d/` fragment, row checked off in `HANDOFF.md`.
