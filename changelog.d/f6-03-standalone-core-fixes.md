### Fixed

- HTTP/3 is drained on shutdown instead of closed: a request still being
  answered over QUIC finishes (GOAWAY, then the requests in flight, within the
  stop's deadline) rather than being cut mid-response.
- Core task logs read through `tasks.Client.Log` are redacted for the caller,
  so user-identifying text in a run's log lines needs `core:users.view` on
  every caller of the client, not only on `GET /api/core/v1/runs/{id}/log`.

### Security

- The journal's live tail topic (`core.log.recorded.v1`) and the six outbox
  operator routes require every core scope of the old `settings.manage` atom
  (`rbac.OperatorRequirement`), not `core:system.manage` or
  `core:system.view` alone, which a custom role can hold by itself. Neither
  surface is mounted yet; this sets what they require before the F6-03 events
  flip mounts them.
