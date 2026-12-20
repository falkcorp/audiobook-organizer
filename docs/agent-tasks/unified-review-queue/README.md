<!-- file: docs/agent-tasks/unified-review-queue/README.md -->
<!-- guid: ea758af3-16c4-4376-837a-e55cc53f2faa -->

# One review queue for everything: task index

Owner's ask (2026-12-20): the default review queue is everything that needs him
(metadata applies, dupe merges, other review items, job outcomes), with a section per
type, on desktop and phone. Later the separate Dedup and Metadata tabs go away. **Right
now: applying metadata.**

**Read the design first:** [`docs/plans/2026-12-20-unified-review-queue.md`](../../plans/2026-12-20-unified-review-queue.md)
(what exists, the 12 holes found in review, the section table, the summary route).
Then [`../HANDOFF.md`](../HANDOFF.md) sections 1 to 5 (setup, build, rules, PRs).

## Rules for every task here

- **Federated, not copied.** Never write metadata candidates or dedup pairs into
  `review_queue` rows. Each section reads its existing source; actions call the
  source's existing routes so pins, the apply gate, merge jobs and 409 stale checks keep
  working.
- **No new write routes.** The only new server route is `GET /api/v1/review/summary`.
- **Phone bundle stays small.** `web/src/components/inbox/` must not import the lane
  hooks (`components/review/lanes/use*Lane.ts`). Lift small pure helpers into `web/src/lib/`
  instead (phase 0 did this with `lib/candidatePin.ts`).
- **Every card says why** (plan §4.5, owner requirement): a "Why this is here" block of
  plain sentences with the rule and the facts it used (e.g. "same audio, but B is twice
  as long"), plus any doubts as warnings. Reasons come from the server code that decided,
  as `reasons: [{code, text, facts}]`; the client only renders them. A card with no reason
  is a bug; test for it.
- **Destructive actions confirm**, and none is bulk on the phone.
- Phase 0 (phone metadata apply at `/books/m/apply`, `web/src/mobile/screens/MobileApply.tsx`,
  back button) was built by another thread on branch `claude/project-thread-15thjl`.
  Check it merged before TASK-02; build on it, don't duplicate it.

## Tasks

| # | Task | Model | Depends on |
| --- | --- | --- | --- |
| 01 | [`GET /review/summary`](TASK-01-summary-route.md) with Metadata, Needs attention, Folder groups | Opus | none |
| 02 | [Shared inbox kit + Metadata section](TASK-02-shared-inbox-metadata.md) | Sonnet | phase 0 merged; stub 01 |
| 03 | [Desktop "All" lane, phone Review tab, badges](TASK-03-desktop-and-phone-shells.md) | Sonnet | 01 + 02 |
| 04 | [Metadata "Apply all ready"](TASK-04-apply-all-ready.md) | Sonnet | 03; owner D4 |
| 05 | [Needs-attention + Folder-group cards](TASK-05-attention-and-regroup-cards.md) | Sonnet | 03 |
| 06 | [Authors & series + Repairs sections](TASK-06-authors-repairs-sources.md) | Sonnet | 03; beside 05 |
| 07 | [Duplicates section behind a setting](TASK-07-dupes-source.md) | Opus | 03; dupes fix deployed |
| 08 | [Prod check and dupes switch-on](TASK-08-prod-check.md) | Claude | all deployed |
