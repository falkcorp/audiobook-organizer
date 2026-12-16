### Changed

- Web: every in-app page link, `navigate()` call and route path now takes its URL from one table, `web/src/lib/pagePaths.ts`, and a guard test fails on a new hand-written page path. No URL changes yet: this prepares the web shell flip (F9-03), where moving the audiobook pages under `/books/` becomes a one-file change.
