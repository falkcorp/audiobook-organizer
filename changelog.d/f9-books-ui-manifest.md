### Changed

- Books now declares its web UI (pages, nav entries, settings panels, widgets, the Accounts tab, the Activity pane and the setup steps) in its server manifest, and `/api/core/v1/modules` lists those IDs. The web module's `manifest.gen.ts` is generated from that declaration (`TestBooksManifestTS_Fresh`), so the shell, which drops any item the server did not declare, will mount every books piece at the F9-03 flip. Nothing is served differently yet.
