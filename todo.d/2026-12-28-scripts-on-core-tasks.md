- [ ] **SCRIPTS-OLD-JOB-ROUTES** Move the helper scripts off the deleted
      `/api/v1/operations/v2` routes: `scripts/repairs_fixer_run.py`,
      `scripts/added_at_backfill.py`, `scripts/transcribe_monitor.py` and
      `scripts/api_examples.sh` still poll or start jobs there and have got 404
      since jobs moved to core. Use `/api/core/v1/tasks/runs/{id}` and
      `POST /api/core/v1/tasks/definitions/{kind}/runs`, or delete the ones whose
      one-time job is done.
- [ ] **ACCESSLOG-DEAD-STREAMS** `skipAccessLog` in
      `core/internal/httpmw/accesslog.go` names only the two deleted operations
      streams. Drop it, or point it at the core event stream if that one should
      stay out of the access log.
