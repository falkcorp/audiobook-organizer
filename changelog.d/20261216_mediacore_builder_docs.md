### Added

- mediacore builder docs: a hand-written guide for writing modules and apps (`core/docs/README.md`), a generated reference of every config key, permission, storage owner, task kind, event topic, metric family and route core registers (`core/docs/reference/`, written by `make -C core coredoc`), READMEs for core and the three `@mediacore/*` packages, and a package comment for `core/log`. `make -C core ci` now fails when the reference is stale (`coredoc-gate`), and the nightly split-readiness report's SC6 measures it instead of reporting "not applicable".
