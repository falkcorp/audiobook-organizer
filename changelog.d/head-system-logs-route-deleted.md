### Removed

- After the tasks cutover, the old `GET /api/v1/system/logs` route is gone
  (it answers 404). Use `GET /api/core/v1/system/logs`, which reads the
  core log journal. The old route had returned an empty list since
  September.
