### Fixed

- The system log is readable again after the tasks cutover.
  `GET /api/core/v1/system/logs` answered 404 because the core log journal
  was never switched on: nothing recorded log lines into it and its routes
  were never mounted. The journal now records from boot and its routes are
  served. The old `/api/v1/system/logs` had been returning an empty list
  since September, because nothing wrote the rows it reads.
