### Removed

- **The Repairs page no longer carries the old job system's paths.** Trials and
  applies are always runs of the fixer's own task kind, so the code that stored a
  trial beside an old operation (`SavePlan`, `LoadPlan`, `PrunePlan`) and the
  owner-grant store nothing could redeem any more are deleted.

### Fixed

- **An error that names another user is hidden again on the Repairs page.** The
  last run's error text was shown to every caller who may use the fixer since jobs
  moved to core; it needs the user-management permission.
