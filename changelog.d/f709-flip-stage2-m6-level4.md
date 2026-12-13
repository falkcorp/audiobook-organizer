### Changed

#### Integrations on core: M6 and books.level-4 run at boot (F7-09 flip, stage 2)

The boot now runs M6, the integrations cutover, and raises books' storage level
to 4 (`books.level-4`, before every data step; M6 after it and M5, M8 after
M6). M6 moves HEAD's metadata sources, AI endpoints, OpenAI key, Deluge client,
webhook plugin, import paths, AI jobs and provider holds into core's
integrations, library, AI and notify stores and drains the legacy rows. At the
flip `aijob:`, `aijob_batch:`, `aijob_payload:`, `import_path:`,
`provider_daily_budget:`, `provider_throttle:`, `counter:import_path` and
`idx:sidx:dirty:` are retired claims and `rootscan:` is books' new read-write
family; the settings blob stays read-write (M2 and M6 both drain it, so both
name it as a residual key).

M6's inputs come from the boot: `enable_ai_parsing` and the operator's
effective values through `Importers.Lookup`, which now applies the stored
`c/config/` layer at P4b (it read only the operator layers before). After the
data steps each cutover catalog's `Repair` hook runs (books':
`m6.RepairMetadataCredentials`). `storage migrate --dry-run` binds the
integrations importers and prints each cutover step's preview (M6's plan),
ruling R15.

A build at books level 3 refuses a store level 4 raised (exit 78, nothing
written). The ABO flip crash matrix seeds M6 rows and breaks the level-4 stamp
and M6's plan, chunk and state records; the instance importer's audit sequence
lease is labelled with the chunk's crash-matrix region and the Repair hook has
its own (`integrations.cutover.repair`).
