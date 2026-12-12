### Changed

#### Class-i settings read from their native stores (F7-09 flip, stage 3)

The 16 class-i settings left `config.Config`: `root_dir`, `path_aliases`,
`protected_paths`, `deluge_path_mappings`, `itunes.path_mappings`,
`metadata_sources`, `ai_endpoints`, `openai_base_url`, `deluge_web_url`,
`download_client` and `plugins`. Each is read through a reader the books
module installs at Register over its native store: the library root and its
aliases from `core.library.roots` (the `books-library` entry,
`internal/libroot`), protected paths from `core.library.protected_paths`, the
Deluge and iTunes path mappings from `core.library.mappings`, and the Deluge,
OpenAI, AI endpoint and metadata settings from their integrations instances
(metadata credentials from the secrets M6 bound under each instance's
declared field). The Facade's residual branch (`config_residual.go`,
`appconfig.Residual`) and the five `ai_backend.*` view keys are deleted; a
`root_dir` write, the first-run wizard's key, now writes the `books-library`
entry of `core.library.roots` (R13). New arch guards keep the fields and the
residual branch from coming back. The webhook plugin and the AI callers stay
on HEAD until stage 4; plugins are not configured in the meantime.
