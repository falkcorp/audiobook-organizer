### Fixed

- **The restore offer opens quickly on a long job history.** Opening it read the
  whole history again for every 1,000 jobs in it, which took minutes on a large
  library. It now reads only the jobs that ended after the restore point.
