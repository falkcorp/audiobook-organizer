### Added

- Plan `docs/plans/2026-12-retire-head-job-system.md`: how to remove the old job system
  that stayed behind as a forwarder after jobs moved to the core task engine (the op
  registry, HEAD's scheduler, `pkg/ops`, the plugin defs). It is measured against `main`,
  lists about 25 PRs in order with the tests and guards each needs, and sets out
  questions for the owner. No code changes.
