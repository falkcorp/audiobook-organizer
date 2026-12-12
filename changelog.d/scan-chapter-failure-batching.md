### Fixed

#### Library scan no longer floods the journal with one warning per chapter-probe failure

A library scan probes every new or changed book for chapters (ffprobe for
embedded chapters, mediainfo/ffprobe for per-track durations) and logged a
Warn for every failure. On prod (2026-12-12) that was a warning for almost
every book, and the flood kept journald busy enough to add to U0's CPU load.
Failures are now aggregated per scan run: the first failure of each
(stage, reason) pair is still a Warn so a new failure mode shows at once,
each later one is a Debug line, an Info rollup is logged every 1,000
failures, and the end of the run logs one summary with counts by reason
(timeout, file missing, corrupt file, probe tool missing, store error, ...)
and three sample paths each. Calls outside a scan run still log per call.

#### Chapter probes are capped at half the CPU cores

Probe subprocesses were bounded only by the scan's worker count, which
defaults to max(NumCPU, 4), so every core could run an ffprobe or mediainfo
at once on top of the workers' own parsing and hashing. A process-wide
semaphore now caps chapter and duration probes at NumCPU/2 (at least one),
shared by concurrent scans. Time spent waiting for a slot does not count
against the 20 s probe timeout.
