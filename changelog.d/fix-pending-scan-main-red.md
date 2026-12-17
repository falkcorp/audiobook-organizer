### Fixed

#### Library page no longer breaks when the pending-scan count can't be read

The new "Pending scan" chip crashed the whole Library page when the server
answered with something other than a pending-scan page. It now shows as a
load error instead. Also brings the route, enqueue and task-parent checks up
to date with the new scan-processing kind.
