### Changed

- While the nightly database backup runs, automatic background jobs wait: queued
  ones are not started, and running ones, library scans included, pause between
  items and go on afterwards. Everything a signed-in person starts by hand still
  runs at once. The job list says what a waiting job waits for, and the time a job
  spends paused does not count toward its time limit.
- Pausing background jobs now also pauses the maintenance and repair jobs that are
  already running, between items. Before, it only kept new ones from starting.
