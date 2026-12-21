### Added

- Library fixes are sorted into eight groups (`internal/fixgroups`): Fix authors and
  narrators, Fix titles, Fix series, Fix duplicates and split books, Fix versions, Fix
  files and paths, Fix metadata and tags, Check indexes and records. All 161 fix-family
  operations are either in one group (124) or listed as housekeeping, a tool or a child
  batch (37). A new test fails the build when a fixer joins no group, and CLAUDE.md now
  says to extend an existing member before adding one. The grouped Check / Fix
  operations and their UI follow (plan: `docs/plans/2026-12-21-grouped-fix-operations.md`).
