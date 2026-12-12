### Added

#### Module SDK: the F7 members and M6's importers, declared dark (F7-09 pre-PR)

`core/module` gains the integrations flip's SDK surface so the F7-09 flip only
has to wire it: `Manifest.Requires` with the new `CapabilityRequirement` type,
`Manifest.Library`, `Registrar.Adapter`, `Registrar.AICapability` and
`Registrar.DerivedIndex`, `Deps.Library`, `Deps.HTTP`, `Deps.Integrations`,
`Deps.Downloads`, `Deps.AI`, `Deps.Notify`, and `Deps.Storage.Indexes` and
`Deps.Storage.Derived`. P1 now checks the shape of `Requires` and `Library`
entries (known kind or role, a `Why`, no duplicates); the registrar checks an
adapter's ID and kind and validates an AI capability with the router's own rule
(`ai.ValidateCapability`), and records each for the flip. No in-tree module sets
or calls any of them yet, and every new `Deps` handle stays nil until the flip
builds the services, so nothing changes at runtime.

`module.Importers` gains what books' M6 step needs (ruling R14): the
`Integrations`, `AIJobs` and `Notify` importers (late-bound, refusing until the
flip binds them), and four late-bound reads in the `OperatorSet` pattern:
`SecretNames` and `SecretValue` (integration secrets only), `PassthroughValues`
(the operator layer) and `Lookup` (the module's own `modules.<ID>` keys only).
The kernel binds the four reads at P4b next to `OperatorSet`; no cutover step
reads them yet.

The kernel also gains a late-bound task stager for the AI router (ruling R4) and
`kernel.IntegrationLegacyRoutes`, mirrored as `app.Options.IntegrationLegacyRoutes`,
the public way for an app to name its legacy probe routes to the integration
routes (ruling R5). Both are unused until the flip mounts those routes.
