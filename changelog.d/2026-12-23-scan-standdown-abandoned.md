### Fixed

#### A scan stand-down no longer waits out its lease for an abandoned scan

If a running library scan ignored its cancel long enough for the operation
registry to abandon it, an apply that was waiting for the scan to stop stayed
blocked until its five minute lease ran out, and only then reported that the
scan did not park. The wait now ends as soon as the scan is abandoned, with an
error saying the scan could not park. Jobs that retry, such as repair applies,
try again as before.
