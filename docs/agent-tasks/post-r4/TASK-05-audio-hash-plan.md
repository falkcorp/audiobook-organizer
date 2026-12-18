<!-- file: docs/agent-tasks/post-r4/TASK-05-audio-hash-plan.md -->
<!-- guid: d39df67f-f72c-4b26-b2c3-ed952a31baaa -->

# Audio evidence for retagged chapter copies

Owner review is required before implementation. Leave skipped_retagged_copies
in force. A change to the title guard alone cannot establish identical audio.

## Measure and cache

1. On generated fixtures, remux identical audio with different cover art and
   tags. Compare a complete demux of the single audio stream with ffmpeg
   stream copy and SHA-256 output. Include codec, sample rate, channels,
   duration and digest format version in the comparison. Reject multiple
   audio streams, decode errors, empty output, timeouts and file changes.
   Window fingerprints can identify candidates but a partial match cannot
   establish equality. Re-encodes stay unresolved.
2. Compute only for unresolved candidate pairs during an explicit preview.
   Start with two cancellable workers sharing the file I/O limit. Use a
   per-file timeout and checkpoint completed pairs. Keep results in a
   bounded run-local cache keyed by file identity, size, nanosecond mtime
   and algorithm version. A restart recomputes cache misses. Avoid a store
   migration until measured reuse justifies one.
3. Measure a representative sample first. At 65,000 files averaging 100 MB,
   a cold pass reads 6.5 TB. At 100 MB/s aggregate this takes about 18 hours
   plus process startup and contention. At 50 ms per spawn two workers spend
   another 27 minutes launching tools. Report bytes, cache hits and failures.

## Decision and rollout

Preview a distinct copy-only reason for a unique parent with equal complete
streams. Retain all identity, title, ambiguity, ownership and duration gates.
Reopen both sources and repeat proof at apply. A changed path or failed
proof holds the row. Never repoint, delete or overwrite on this evidence.
Require separate approval for any relaxation of the retagged-copy hold.

Test different final packets, truncated input, same-length unrelated audio,
multiple parents, changed tags, a changed file between phases, cancellation
and missing ffmpeg. Verify the proposed action cannot reach the repoint
path. Compare preview counts with the feature disabled and review every
new match on a disposable copy before allowing any apply.
