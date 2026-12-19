<!-- file: docs/agent-tasks/remove-itunes/TASK-02b-remove-itunes-web-ui.md -->
<!-- guid: 1d659f32-378d-48e8-afd9-363432ede4b3 -->

# TASK-02b: remove the iTunes UI

**Model:** Sonnet · **Priority:** P2 · **Effort:** M · **Topic:** `remove-itunes-ui`

Remove `web/src/components/settings/ITunesImport.tsx`, `ITunesTransfer.tsx`,
`web/src/modules/books/pages/ITunesSettingsPanel.tsx`, `ITunesStep.tsx`, their routes,
nav entries, API client calls to `/api/v1/itunes/*`, and iTunes columns/badges/filters in
the review, dedup, book detail and library views (`grep -ril itunes web/src`, ~40 files).
Keep read-only display of a file's path. Don't edit `web/src/types/generated/` by hand
(regenerate after 02a). `make web-test` and the affected Playwright specs must pass.
