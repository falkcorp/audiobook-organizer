- [ ] **AUDIT-POST-STOP-EMITS-DURABLE** Make audit events that arrive after the audit
      writer stopped reach a durable record. Today `audit.Store.Emit` refuses them (counts them
      in `audit_dropped_total` and `Store.PostStopEmits`), and Run's stop logs their count in
      one ERROR line after the workers and hooks stopped (core/kernel `logPostStopAuditEmits`);
      the `core.audit.records_lost` record is written before they can arrive, so it never
      holds them. Design question, for the coordinator before any code: either the writer
      stops last (after the hooks, with the stop budget re-cut so the hooks are not starved
      and the grant rule in 05-health 5H.4 is amended), or a final persisted count of
      post-stop emits is written before the storage closes (the storage close is R3's, so
      this needs its gate). `TestAudit_PostStopEmitsDurableByTheirDueDate` (core/audit)
      fails on or after 2026-12-12 while they still reach no record; replace it with a cell
      for the chosen design. Does not gate the deploy.
