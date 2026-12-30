<!-- file: docs/plans/2026-12-20-unified-review-queue.md -->
<!-- guid: 01a6c4a0-e191-46d2-b619-2a6544b15bbd -->

# One review queue for everything that needs the owner

Status: **built**; §9 lists what differs from the text. Owner decisions are listed in §7; the task files in
[`docs/agent-tasks/unified-review-queue/`](../agent-tasks/unified-review-queue/README.md)
build it in the order of §6.

## 1. The ask (owner, 2026-12-20)

> My end goal is to have the default review queue be everything that needs reviewing,
> merging, metadata applied, anything that needs to be done. It just has a section in
> there ... and the review queue can handle all the different types of objects and jobs
> that it needs to handle. Not just in the progressive web app, I mean in the app
> completely. Eventually I'm gonna be able to get rid of the Dedup tab and the Metadata
> tab ... but for right now, I just need to be able to apply metadata.

Same message, other points handled by other work: a back button and metadata apply on
the phone (phase 0 below), and dupes comparing a file fragment with a whole book.

## 2. What exists today (checked on `main` f742e04)

The premise "the queue only handles one kind of thing" is half right.

| Surface | What it is | Data source | Count shown |
| --- | --- | --- | --- |
| Desktop **Review** page (`components/review/ReviewWorkspace.tsx`) | Already one page with five **lanes**: Dupes, Metadata, Queue (regroup), Authors & series, Repairs. Opens on Metadata when the URL names no lane. | Each lane its own: `GET /audiobooks/metadata/cache/review` (snapshot), `GET /dedup/candidates`, `GET /review/items`, author/series duplicate lists, repair fixer plans | Nav badge = `GET /review/count`, which counts **only** `review_queue` rows (regroup holds). Metadata and dupes are not in it. |
| Phone app `/books/m` (`web/src/mobile/`) | Tabs Home, Review, Dupes, Tasks | Review tab = `review_queue` rows only. Dupes tab = dedup pairs. | none |
| `review_queue` store (`internal/books/store/review_store.go`) | The one generic queue: `Kind`, `Payload`, status `pending/approved/rejected/applied/applying/needs_attention`, approve/reject with `updated_at` as the concurrency check | regroup producers only | `/review/count` |

So on desktop the lanes are already "one page, sections by type". What is missing:

1. **No default "everything" view.** You pick a lane first; nothing shows what needs you
   across lanes, and the badge undercounts (it ignores metadata and dupes).
2. **The phone has no metadata section** (being added now, phase 0).
3. **The Dupes lane's results are not trustworthy** (owner: "absolute garbage"; a fix
   is in progress in the thread "Stop flagging different-length books as exact dupes").

## 3. Adversarial review of the idea

Each point is a hole in a naive "put everything in one queue" build, and what this
design does about it.

1. **"Everything" is ~40,000 cards.** 2026-12-16 census: 30,222 primary books have a
   metadata gap, 13,370 have a fresh candidate, ~10,000 dedup pairs were pending
   (2026-12-08). Of 13,370 fresh-candidate books, the unattended gate would apply 171.
   A literal "everything" list is unusable on a phone and makes the badge meaningless.
   **Design:** the default view shows *actionable* items only (§4.3): a decision exists
   and the evidence is good enough to decide from the card. The rest stays reachable from
   each section's "open full view" (the existing lanes, with every filter).
2. **Migrating everything into `review_queue` rows creates two sources of truth.** A
   metadata card's truth is the cached candidate + its pin hash; a dupe pair's truth is
   the dedup candidate row. Copying them into queue rows means every refetch, merge,
   apply or rescan must also update the copy, and the copy drifts (the stale-pin bug of
   2026-12-16 is exactly this class). **Design:** a *federated* queue. Each source stays
   where it is and is read through a common section adapter; nothing is copied. Actions
   call the source's existing endpoints, so every safety check (pins, apply gate, merge
   job, gone-check, 409 on stale `updated_at`) stays in one place.
3. **The same book shows up in several sections.** A book can have a metadata card and a
   dupe pair. Applying metadata to a book that is about to be merged away is wasted, and
   an apply's MATCH-4 step can itself merge books, killing other cards. **Design:** every
   card carries the book ids it touches; after any action the client drops other loaded
   cards naming a book that is now gone (merged or trashed) and re-reads them. Cards show
   an "also in Dupes" chip so the owner can decide which to do first.
4. **Stale cards on the phone.** The phone keeps a list open for a long time. A forced
   candidate refetch changes the pin hash, so the apply is refused as `stale_candidate`
   (known gotcha). **Design:** a stale refusal reloads that one card in place with the
   new candidate and says "this changed, check again"; it is never shown as a failure.
   Dedup and regroup already refuse stale decisions (409); same handling.
5. **Applies can sit behind another run's write lock.** A preview or backfill run holding
   the books write set blocks applies (seen 2026-12-16). **Design:** card applies run in
   background mode (`{background: true}`), the card shows "queued" with the run link,
   and the outcome is read from `GET /audiobooks/:id/outcomes?stage=candidate_apply` as
   phase 0 already does.
6. **Counts are expensive.** The metadata snapshot query has its own long timeout; the
   badge polls. Five sources counted on every poll would load the server. **Design:** one
   summary endpoint (§4.2) that caches per-source counts for 60 s and reads the metadata
   count from the snapshot's facets (no rescan). The badge reads that.
7. **Destructive actions on a phone.** A dedup merge and a regroup "combine" delete book
   rows. **Design:** destructive actions always confirm; no bulk destructive action on the
   phone. Bulk is allowed on the phone only for metadata "apply all ready" (decision D4).
8. **Hidden books.** Books can be hidden from everyone but the owner (audience). The
   queue needs `library.edit-metadata` to act, so non-owners mostly can't use it, but the
   summary and every list must go through the same audience filter as the lanes. Verify
   per source; the metadata snapshot and dedup list are the ones to check.
9. **Interleaving sections into one sorted list.** A global sort across sources needs a
   k-way merge with one cursor per source and a common priority scale nobody can define
   honestly (how does a 92% metadata match rank against a dupe pair?). **Design:** no
   interleaving. "Everything" is the sections stacked in a fixed order, each sorted by its
   own rule, each showing its first few cards with "more". The order is the owner's
   priority: Metadata first.
10. **Job outputs.** "Jobs" in the ask means runs that need a decision: review items in
    `needs_attention`, metadata applies that failed or were refused for a reason the owner
    can act on, repair plans waiting for approval. A run that failed with nothing to
    decide stays in Activity; the queue is not a second Activity page.
11. **Removing the Dedup and Metadata tabs too early.** The lanes hold the power tools
    (select all matching, chip filters, clusters, compare drawer, CSV). **Design:** the
    lanes stay as each section's full view; what goes away is having to *start* there.
    The phone's separate Dupes tab is removed once the Dupes section lives in the queue.
12. **A second review surface.** The 2026-10 workspace work existed to remove a
    fragmented review UI. **Design:** the queue is a new lane-like view *inside* the
    existing Review page (desktop) and the Review tab (phone), built from shared
    components, not a new page.

## 4. Design

### 4.1 Sections and sources

A section is a source adapter: how to count it, list its actionable items, render a
card, and act on one. Shared code lives in `web/src/components/inbox/` (no imports from
the 3,500-line lane hooks, so the phone bundle stays small).

| Section (order) | Source (existing) | Actionable = | Card actions |
| --- | --- | --- | --- |
| Metadata | `GET /audiobooks/metadata/cache/review` view=page with the phase 0 preset (sort=confidence, hide applied/rejected/no_match/runtime/multi_book) | best cached candidate fresh and not owner-rejected | Apply (owner pick, `row` pin), Not this one (owner reject), No match, Open book |
| Needs attention | `GET /review/items?status=needs_attention`; metadata `failed_apply` chip | a stuck or refused job outcome with a next step | per kind: Retry, Abandon, Open |
| Duplicates | `GET /dedup/candidates` limited to trusted bands (after the dupes fix) | pending pair whose whole-book evidence is shown | Keep A, Keep B (confirm), Not dupes, Compare |
| Folder groups | `GET /review/items?status=pending` (regroup kinds) | pending hold | Approve (confirm if destructive), Reject |
| Authors & series | author/series duplicate groups | a merge suggestion | Merge (confirm), Not the same, Open |
| Repairs | repair fixers with a plan waiting for approval | plan rows ready | Open in Repairs (no inline apply in v1) |

Adding a source later (a new producer, a new job kind) is one adapter file plus its
card; nothing else changes. That is the "handles all types of objects and jobs" part.

### 4.2 Server: one new read-only route

`GET /api/v1/review/summary` (permission `library.view`, audience-filtered):

```json
{
  "generated_at": "...",
  "sections": [
    {"id": "metadata", "actionable": 1234, "total": 13370, "state": "ok"},
    {"id": "needs_attention", "actionable": 7, "state": "ok"},
    {"id": "dupes", "actionable": 0, "state": "disabled", "reason": "dupes_section_off"},
    {"id": "regroup", "actionable": 12, "state": "ok"},
    {"id": "authors", "actionable": 40, "state": "ok"},
    {"id": "repairs", "actionable": 3, "state": "ok"}
  ],
  "total_actionable": 1296
}
```

- Counts are computed by the same filters the section lists use (one shared Go function
  per source, so the badge and the list cannot disagree), cached 60 s, and a source that
  errors or times out answers `state: "unavailable"` instead of failing the whole call.
- The nav badge and the phone tab badge read `total_actionable`. `/review/count` stays
  for the Queue lane and old callers.
- Lists and actions use the existing per-source routes. No new write routes.
- New route = new row in `internal/server/legacy_manifest.go` (a test enforces it) and in
  `docs/reference` if routes are listed there.

### 4.3 What "actionable" means per section (v1)

- Metadata: the phase 0 preset. Sorted by confidence; within a confidence band, books
  whose owner-pick apply would pass the gate first. The card shows the gate warning
  (identity stale, runtime off) when there is one; an owner pick may still apply.
- Duplicates: off by default (`review.queue_dupes_enabled`, setting, default false)
  until the dupes fix is live and a 30-pair spot check is clean (Claude, TASK-08).
- Everything else: what its lane shows as pending today.

### 4.5 Every card says why (owner requirement, 2026-12-20)

> Have it give a reason why it thinks these are actionable for each one. If it's the same
> exact file but the other file is double in length say that. Say why it thinks what it did
> so that we can clearly see more than just the numbers but the logic applied.

Every card, in every section, carries a **"Why this is here"** block: one to three plain
sentences stating the rule that put the item in the queue and the facts it used, then the
numbers. Numbers alone (a score, a band, a percentage) are not enough.

- **The reasoning comes from the server code that made the decision**, not from the client
  guessing afterwards. Each source returns `reasons: [{code, text, facts}]`: `code` a stable
  id (`same_audio_double_length`, `asin_match`, `title_author_match_runtime_off`, ...),
  `text` the sentence shown, `facts` the values it used (both runtimes, both file counts,
  which fields matched). Where the classifier, matcher or gate already computes these, expose
  them; do not re-derive them in a second place that can disagree.
- **Doubts are reasons too.** If something argues against the suggestion (runtime 2x, one
  side has a single file, ASIN missing on one side, gate would refuse without an owner pick),
  the card says so in the same block, marked as a warning.
- Examples:
  - Dupes: "Same audio fingerprint on the first 3 files, but B runs 21h 40m and A 10h 50m
    (2x). B probably holds every file twice; keep A and check B's files."
  - Dupes: "Same ASIN B07XYZ, same narrator, runtimes within 1% (10h 50m vs 10h 47m)."
  - Metadata: "Matched by ASIN on Audible. Title and author agree; runtime 10h 50m vs
    Audible 10h 52m. Adds narrator, series position 3, cover."
  - Metadata warning: "Found by searching the transcript of chapter 1, not by title; the
    current title is a folder name. Your pick lifts the stale-identity check."
  - Folder group: "7 files in one folder named Disc 1..Disc 7 with one title and author;
    the classifier suggests combining them into one book."
- The thread "Stop flagging different-length books as exact dupes" is building this for dupe
  and metadata cards now. TASK-02 and TASK-07 reuse its fields and wording; read its PR first.

### 4.4 Where it shows

- **Desktop:** a new first lane, **All**, in `LANE_ORDER`, and the page opens on it when
  the URL names no lane (today: Metadata). Each section header links to its full lane
  (`?lane=metadata` etc., same deep links as now). `?lane=all&section=metadata` scrolls to
  a section.
- **Phone:** the Review tab becomes the queue (sections stacked, first 5 cards each, "More"
  opens the section alone). Phase 0's `/books/m/apply` screen becomes the Metadata section's
  "More" view rather than a separate tab. The Dupes tab goes when the Dupes section is on.

## 5. Out of scope

- The dupes comparison fix itself (other thread).
- Writing new producers. The queue reads what exists.
- Notifications/push for new queue items.
- Deleting lane code. The lanes stay as full views.

## 6. Sequence (metadata first)

| Phase | What | Task | Model |
| --- | --- | --- | --- |
| 0 | Phone metadata apply screen + back button (in flight, branch `claude/project-thread-15thjl`) | (other thread) | - |
| 1 | `GET /review/summary` with Metadata, Needs attention and Folder groups sources | [TASK-01](../agent-tasks/unified-review-queue/TASK-01-summary-route.md) | Opus |
| 2 | Shared `components/inbox/`: section registry, Metadata card + section, stale-card reload | [TASK-02](../agent-tasks/unified-review-queue/TASK-02-shared-inbox-metadata.md) | Sonnet |
| 3 | Desktop "All" lane, phone Review tab = queue, badges read the summary | [TASK-03](../agent-tasks/unified-review-queue/TASK-03-desktop-and-phone-shells.md) | Sonnet |
| 4 | Metadata "Apply all ready" on phone and desktop sections (if D4 = yes) | [TASK-04](../agent-tasks/unified-review-queue/TASK-04-apply-all-ready.md) | Sonnet |
| 5 | Needs-attention + Folder-group cards (move MobileReviewQueue's card into the shared kit) | [TASK-05](../agent-tasks/unified-review-queue/TASK-05-attention-and-regroup-cards.md) | Sonnet |
| 6 | Authors & series + Repairs sources | [TASK-06](../agent-tasks/unified-review-queue/TASK-06-authors-repairs-sources.md) | Sonnet |
| 7 | Duplicates source behind the setting; whole-book evidence card; gone-check drops cards | [TASK-07](../agent-tasks/unified-review-queue/TASK-07-dupes-source.md) | Opus |
| 8 | Prod check: counts, 20 metadata applies from the phone, dupes 30-pair spot check, then turn the dupes section on and drop the phone Dupes tab | [TASK-08](../agent-tasks/unified-review-queue/TASK-08-prod-check.md) | Claude |

Phases 1 and 2 can run side by side (TASK-02 stubs the summary). 5 and 6 can run beside
each other after 3. 7 waits for the dupes fix to be deployed.

## 7. Owner decisions

| # | Question | Recommended |
| --- | --- | --- |
| D1 | Federated queue over existing sources, or move every item into one queue table? | Federated (§3.2) |
| D2 | Default view: actionable items only, or literally every pending item? | Actionable only, with each section's full view one tap away |
| D3 | Dupes in the default queue now, or only after the dupes fix passes a spot check? | After the fix |
| D4 | Allow "Apply all ready (N)" for metadata on the phone? | Yes, metadata only, with confirm and the server's bulk cap |
| D5 | Keep the lanes as full views behind each section, or delete them? | Keep |

## 8. Rollback

Every phase is additive. The All lane can be dropped from `LANE_ORDER` and the phone
Review tab pointed back at `MobileReviewQueue`; the summary route is read-only.

## 9. As built (2026-12-22)

D1 to D5 went with the recommended option. What differs from the text above, and why:

- **"Needs attention" is only what broke.** The `failed_apply` chip also holds every refusal by
  the apply gate and every match that went stale. Those are answers, not failures, and there
  can be thousands, so the section uses a narrower chip, `apply_stuck` (the job itself failed,
  or its files could not be renamed). A book in it is left out of Metadata, so it counts once.
- **Metadata leaves out matches the owner already rejected**, not only rows marked "no match".
- **The counts are for whoever may see the whole library.** Hidden books are left out of other
  users' lists, and a total would reveal them; everyone else gets `owner_only` and keeps the
  old badge.
- **Reasons are built in the web app**, from evidence the rows already carry (as #5515 did for
  the match and pair explanations). Each card opens with why nothing settled it on its own.
- **"Apply all ready" sends at most 500 books at a time**, best first, and shows the number
  once it has checked the list, not on the button. "Ready" means the whole length agrees and
  either the ASIN or both the title and author do. It fills empty fields only.
- **Repairs only links out**, and a fixer counts once its newest trial has rows and no apply
  has started since.
- **The banner still counts held folder groups only.** A permanent "4,000 to review" on every
  page would be noise; the Review badge has the full number.
- **`all` is a view, not a lane.** It has no actions or verbs of its own, so it is not in
  `LANES`; `?chip=` alone still opens Metadata, and `?book=` / `?band=` still open Duplicates.
- **Author and series groups come from the last scan, held in memory.** A restart or a merge
  clears it. The server refills the author groups at boot and within five minutes of a write;
  series groups come only from a scan somebody starts, because there are thousands of them.
- **Duplicates is behind `modules.books.review_queue.dupes_enabled`** (default off; turned on for
  the live server on 2026-12-22) and shows only pairs in the CERTAIN band. The check before that:
  of 11 CERTAIN pairs, 5 had a suggested copy and all 5 were right, and 6 were held for the
  reviewer. In the HIGH band 12 of 13 sampled pairs were different books, so it stays out.
- **The phone's Dupes tab is gone.** Its list, with every band and filter, is the section's full
  view at `/books/m/review/dupes`; the old address redirects there.
- **The separate tabs are gone (2026-12-30).** The desktop page is the queue; a lane is its
  section's full list, opened from "Full view" or the "Full lists" menu (which also reaches the
  lists with nothing waiting), with one button back to the same section. The phone's Apply tab
  became `/books/m/review/metadata`; `/books/m/apply` redirects there.
- **Refused chapter lists are not queue items.** `chapters.refused` rows share the store with the
  folder groups, but the book keeps its chapters and nothing can be approved, so the unscoped
  lists and counts leave them out (`ReviewKindWaitsForDecision`). Read them with
  `GET /chapters/review?reason=refused`.
- **Live check, 2026-12-29 (v0.235.246).** Metadata 4,007, duplicates 11, folder groups 262 and
  needs attention 0 each equal their full list's total; authors 362 and repairs 9 have no list
  total to compare with. A recount takes about 2 s, a cached read 0.02 s. All 262 folder groups
  carry a reason. Not done: the 20 supervised applies from the phone (TASK-08 step 2).
