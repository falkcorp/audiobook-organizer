<!-- file: docs/agent-tasks/remove-itunes/TASK-02c-retire-itunes-config.md -->
<!-- guid: 3261c950-c4a5-481b-babd-e0aee3ae8d1b -->

# TASK-02c: retire the `itunes.*` config keys

**Model:** Opus · **Priority:** P2 · **Effort:** M · **Topic:** `retire-itunes-config`

`core/config` is fail-closed (`ErrUnknownKey`). Deleting a key prod still sets (config
file, `ABO_ITUNES_*` env, override store, `core.library.mappings` with Source `itunes`)
would stop prod booting. Use the retired-key grammar from F3-02 (grep `retired` in
`core/config` and `internal/config`): the key is accepted, ignored and logged once.
Remove `ITunesConfig`, `config/itunes_libraries.go`, the `itunes.*` entries in
`protected_fields.go` and the iTunes path mappings, and the settings validation that
requires `books/itunes` to be protected. Add a test that a config with every old
`itunes.*` key still loads. Leave `protected_paths` alone (TASK-03).
