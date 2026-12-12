### Changed

#### Integrations on core: the kernel and books wiring (F7-09 flip, stage 1)

ABO now boots core's integrations services. A new switch,
`app.Options.IntegrationsBoot` (books: `integrationsFlipOn`, on), claims the
`c/integrations/`, providerhttp, `c/ai/`, `c/notify/`, `c/library/` and index
keyspaces, builds the integrations Registry, the AI router, the library, the
download pool, notify and the full-text index engine at boot, and hands them to
every module as `Deps.Library`, `HTTP`, `Integrations`, `Downloads`, `AI`,
`Notify` and `Storage.Indexes`/`Derived`. ABO enables the Deluge, email,
webhook and OpenAI-compatible core adapters, registers its six metadata
adapters, the whisper server adapter and its 13 AI capabilities, and declares
the integration kinds it uses (none required) and its library roles.
`/api/core/v1/integrations*` and `/api/core/v1/library/browse` are mounted (the
404 of a probe ABO still answers names `/api/v1/ai/test-connection`,
`/api/v1/deluge/status` and `/api/v1/deluge/test-connection`), and the OpenAPI
document and the generated API client carry them.

Core registers `core.integrations.health` (every instance probed on
`core.integrations.schedules.health`; a successful probe clears an AI
endpoint's transient bench, ruling R7, and its capabilities are refreshed),
`core.library.transfer-recover` and `core.index.rebuild`, and runs
`core.integrations.release-holds` and `core.ai.batch-poll` on their native
bodies: HEAD's interim backends are deleted. Release-holds' `provider` param
now names an instance (`metadata/audible`, or a bare ID for a metadata
instance) and releases only its holds (ruling R6). M6's importers are bound at
P4b over a validation Registry built for the cutover only (ruling R3).

HEAD's own AI, metadata, Deluge and notify paths still run beside the new
services until the later stages of the flip move their callers.
