### Changed

#### Book events, notifications and provider gates on core (F7-09 flip, stage 4b)

- Books announces its book events through core: each one is published on
  books' events scope (dedup's on-import check is now a bus subscription) and
  handed to core notify, so webhook and email rules deliver it in core's
  signed `mediacore.notification.v1` format. Books declares all twelve
  notifiable topics (ruling R10); the seven with an emitter publish.
- Removed `internal/plugin`, the webhook plugin, the plugin event bus service
  and every `/api/v1/plugins` route, including `/plugins/:id/settings` and
  `/plugins/:id/health` (ruling R9). Core's
  `/api/core/v1/integrations/notify` instance routes replace them; M6 already
  migrated HEAD's webhook settings to core webhook instances and a rule.
  `GET /api/v1/system/status` no longer carries `plugin_health`.
- Metadata providers are leased through core's provider gate. The metafetch
  source chain is the enabled `metadata/<id>` integration instances, ordered
  by priority, each one through its books adapter. HEAD's per-provider
  HTTP layer, the Google Books daily counter, the throttle registry and the
  circuit breaker are gone, so the daily quota, the holds and the breaker
  are all core's.
  - `GET /api/v1/metadata/providers/throttles` still answers, and reads
    core's holds.
  - To release a hold, use
    `DELETE /api/core/v1/integrations/metadata/instances/{id}/hold`.
  - The Google Books fallback reads the instance's remaining quota from
    core.
  - `google_books_daily_limit` is no longer read; the instance's daily
    limit is the quota.
  - Core's breaker opens after five failures in a row, where HEAD held a
    provider after one 5xx.
  - A disabled Audible instance can no longer be used for ASIN lookups.
- `PUT /api/v1/config` refuses the credentials integration instances own
  (ruling R12). This covers `openai_api_key`, `google_books_api_key`,
  `hardcover_api_token`, `deluge_web_password`, `smtp_password`, the Deluge
  daemon password and the webhook secret. The field error names the
  instance PUT (`PUT /api/core/v1/integrations/<kind>/instances/<id>`) to
  use instead. An operator-environment lock on one of them is still
  reported as locked.
