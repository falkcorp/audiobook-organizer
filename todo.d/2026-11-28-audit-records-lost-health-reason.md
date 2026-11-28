- [ ] **AUDIT-LOST-HEALTH** Decide whether a shutdown that dropped audit records should
      raise a health reason at the next boot. The audit stop-budget fix (core/audit
      `Shutdown`, core/kernel `auditGrant`) already logs one ERROR with the count and writes
      a `core.audit.records_lost` record into the audit log, which survives a restart, so
      an operator reading the audit log sees the loss. A health reason (`audit_records_lost`,
      Degraded for a time window after the record's timestamp, following `eventsProbe` in
      core/kernel/health.go) would make it visible without reading the log. It widens the
      unauthenticated token surface: `audit_` is not in `isPostureReason`
      (core/health/probes.go), so a new token would reach `/readyz` unless it is added to the
      posture list and to `TestPostureTokensGolden`, `TestHealth_UnauthenticatedTokenSetGolden`
      and the 05-health 5H.3.1 token table. If it is ever built it belongs in the
      authenticated detail only, unless someone shows why an unauthenticated caller should
      learn that audit records were lost; the coordinator's view is that they should not.
      It is a product question first, so it goes to the coordinator before any code.
