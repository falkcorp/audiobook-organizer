### Fixed

#### The task restart guard no longer fails a long job that a deploy happened to interrupt

The guard that stops a crash-looping run counted every attempt, so a healthy whole-library job interrupted by its tenth restart was failed as `restart_loop` even though it had been making progress the whole time. It now counts only consecutive restarts that interrupted an attempt which made no progress (`Done` did not move past where the attempt started); a restart after progress resets the count. A queued run is never claimed, so restarts while it waits do not count at all.
