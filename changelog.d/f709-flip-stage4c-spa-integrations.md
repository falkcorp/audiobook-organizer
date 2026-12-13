### Changed

#### Settings page on core's integration instances and library browse (F7-09 flip, stage 4c)

- The Settings page writes every integration credential through core's
  instance routes (`/api/core/v1/integrations/{kind}/instances/{id}`), never
  through `PUT /api/v1/config` (ruling R12): the OpenAI key (`ai/openai`),
  each metadata source's key (`metadata/<id>`), the Deluge Web URL and
  password (`download/deluge`), and webhook and email settings (`notify`).
  The first-run wizard stores its OpenAI key the same way.
- The Plugins tab is replaced by a Notifications tab that lists, edits, adds
  and deletes the `notify` webhook and email instances. The AI backends
  section edits the `ai` instances and reads the per-instance
  `/ai/backends/status` shape.
- The throttle panel releases a held provider with
  `DELETE /api/core/v1/integrations/metadata/instances/{id}/hold`.
- The server folder picker lists through `GET /api/core/v1/library/browse`
  (`/filesystem/home` and `/filesystem/browse` are deleted): it shows the
  directories inside the registered roots (the library and each import
  path), and no longer lists files or folders outside those roots.
- Protected paths are shown read-only: they are a core library setting now
  and no route edits them yet.
