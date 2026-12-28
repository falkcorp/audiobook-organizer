### Removed

- The old task scheduler (`internal/scheduler`'s `TaskScheduler`, its timers, cron and
  daily triggers, and the nightly window checker). It has not started anything since the
  core scheduler took over, so no job's timing changes. The schedule comparison test now
  checks core against the old scheduler's saved answers instead of running it.
