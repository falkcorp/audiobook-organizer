### Fixed

- `core.integrations.release-holds` starts under the operator requirement (every core scope HEAD's `settings.manage` atom grants), not `core:integrations.manage` alone, which HEAD's `maintenance.throttle-reset` never accepted. Its params take HEAD's optional `provider`: empty releases every active hold, a named provider releases that one, and a provider with no active hold is an error that names what is held. Preview lists and releases nothing.
- Cells pin the start requirement of release-holds (`integrations.manage` alone and the operator set minus any one scope are refused) and of the diagnostics export (it stays on `core:system.manage`, which only the `settings.manage` atom grants: `TestAtomTable_SystemManageIsOnlyInSettingsManage`).
