### Fixed

- A scan-queue batch no longer stalls for the 15-20 minutes a fresh database
  backup takes. The post-scan auto-organize starts that backup in the
  background instead of making one folder wait for it, which held up the
  whole batch and the queue behind it.
