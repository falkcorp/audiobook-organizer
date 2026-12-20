<!-- file: docs/agent-tasks/unified-review-queue/TASK-07-dupes-source.md -->
<!-- guid: e64f5232-8591-433b-853b-559ffefbce87 -->

# TASK-07: Duplicates section behind a setting

**Model:** Opus · **Priority:** P2 · **Effort:** M · **Topic:** `inbox-dupes`

**Wait** until the dupes fix ("stop flagging different-length books as exact dupes",
whole book vs file fragment) is merged and deployed. Needs TASK-03.

## Build

1. Setting `review.queue_dupes_enabled` (bool, default false) in the books config, shown
   in Settings > Dedup. Off: the summary answers `disabled`; on: the `dupes` source counts
   pending pairs in the trusted bands only (read the fix's PR for which bands it trusts;
   default to the highest band if it doesn't say).
2. Dupes card: both books side by side (stacked on phone) with **whole-book** evidence:
   total runtime, file count, total size, format, narrator, ASIN, path. Use the
   `include_books` / `include_breakdown` data `GET /dedup/candidates` already returns;
   if whole-book totals are not in it, add them to the response rather than computing on
   the client.
   Plus a "Why this is here" block (plan §4.5), from the dedup scorer's own signals, e.g.
   "Same audio fingerprint, but B is 2x A's length (21h 40m vs 10h 50m): B likely holds the
   files twice" or "Same ASIN and narrator, runtimes within 1%". Reuse the reasons the dupes
   fix PR added; if a signal has no sentence yet, add it in the scorer, not the client.
3. Actions: Keep A / Keep B (confirm; runs `books.dedup.candidate-merge` via
   `api.linkDedupCandidate`, follow the job, it already gone-checks), Not dupes, Compare
   (desktop: the compare drawer deep link; phone: the book pages). After a merge, call
   `dropBooks` for the merged-away book so its Metadata card goes too.
4. Owner rule: never trash a duplicate without comparing; the card is the comparison.
   No bulk merge in the queue.

## Tests

Setting off: no list call, `disabled`; on: only trusted bands; card shows whole-book
totals; merge drops the other section's card. `go test` for the source, `make web-test`.

## Done when

Tests pass, `changelog.d/` fragment, HANDOFF row checked. The switch-on is TASK-08.
