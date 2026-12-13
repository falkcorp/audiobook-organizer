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
