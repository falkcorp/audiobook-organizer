### Fixed

- A bulk metadata fetch over a per-person filter (read, unread, progress) runs for the person who started it again. Since jobs moved to the new system it looked that person up in the old job records, found nobody, and refused the run.
- An AI author scan that is being applied can no longer be replaced or applied a second time while the first apply is running.
- A job that is stopped because it hung saves a debug trace again (Diagnostics, traces).

### Changed

- Filtering the activity log by a job finds its entries under both the job's old and its new name.
- The job alerts and the overnight dashboard read the counters of the job system that runs the jobs. They watched the old system's counters, which had stopped moving.

### Removed

- The old job engine, the old plugin SDK, their metrics (`operations_*`, `op_items_*`) and the checks that watched them. Every job already ran on core's task system.
