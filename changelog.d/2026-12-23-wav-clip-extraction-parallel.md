### Fixed

- `maintenance.extract-wav-clips` now works on 4 books at once. The clip pool was serial in practice because the hashes ran under the lock that guards the tallies. Per-book log lines stay in book order.
- A failed or cancelled clip cut no longer leaves a partial WAV in the clip cache, where later runs took it as already cached. A cancelled run stops starting new cuts, returns the cancel error and counts no book as failed for it. A book whose hash write-back the cancel stopped keeps no cached clip, so the next run does it again.
