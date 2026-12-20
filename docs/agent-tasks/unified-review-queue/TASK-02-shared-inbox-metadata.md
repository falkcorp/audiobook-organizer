<!-- file: docs/agent-tasks/unified-review-queue/TASK-02-shared-inbox-metadata.md -->
<!-- guid: 023e6a30-1a75-4e00-965a-5668ffcb6c4a -->

# TASK-02: shared inbox kit + Metadata section

**Model:** Sonnet · **Priority:** P1 · **Effort:** M · **Topic:** `inbox-kit`

Read [README.md](README.md) and the plan §3 (points 3-5) and §4.1 first. Phase 0 must be
merged: `web/src/mobile/screens/MobileApply.tsx`, `web/src/lib/candidatePin.ts`.

## Build

1. `web/src/components/inbox/` with:
   - `sections.ts`: a registry like `components/review/lanes/index.ts`. A
     `SectionAdapter<T>` has `id`, `label`, `order`, `fullViewHref` (desktop lane deep
     link and phone "More" route), `list(cursor, limit, signal)`, `bookIds(item)`,
     `key(item)`, and a `Card` component. Typed as a `Record` over a `SectionId` union so
     a missing section fails to compile.
   - `InboxView.tsx`: reads `getReviewSummary()` (stub it until TASK-01 lands), renders
     sections in order, each with its count, first N cards (prop, 5 on phone), "More",
     and a state line for `disabled`/`unavailable`. Hidden when actionable = 0.
   - `useSectionItems.ts`: loads one section's page, exposes `remove(key)`,
     `reload(key)`, and `dropBooks(ids)` (plan §3.3: after any action, drop other loaded
     cards that name a book that is now gone, then re-read).
2. Metadata section: move phase 0's card into `components/inbox/metadata/MetadataCard.tsx`
   so the phone screen and the desktop use one card. Card shows cover, current vs proposed
   title / author / narrator / series+position / ASIN, confidence, the gate warning if any,
   and an "also in Duplicates" chip when a dedup pair names the book (skip the chip while
   the dupes section is disabled). Actions: Apply (owner pick: `row` pin, background
   mode), Not this one (owner reject), No match, Open book.
   Plus a "Why this is here" block (plan §4.5): how the candidate was found (ASIN,
   ISBN, title+author search, transcript search), which fields agree, the runtime
   comparison, what the apply adds, and any gate warning as a warning line. Build the
   reasons server-side in the cached review page rows (where the match and gate logic
   lives), reusing the fields the dupes/metadata reasoning PR added; the card renders them.
3. Stale handling: an apply refused as `stale_candidate` (or a 409) reloads that card in
   place with "This changed since you opened it. Check again." Not an error toast.
4. Queued handling: while the background apply waits or runs, the card shows "Applying"
   with a link to the run; the outcome comes from `GET /audiobooks/:id/outcomes?stage=candidate_apply`
   (as phase 0 does). Applied cards leave the list; refused ones show the plain reason.
5. `MobileApply.tsx` becomes a thin wrapper over the Metadata section (full list).

## Tests

Go: review page rows carry non-empty reasons. Vitest: every card renders a reason; registry covers the union; stale refusal reloads one card; outcome refused shows
reason; dropBooks removes cards for merged books; the inbox folder imports nothing from
`components/review/lanes/use*`. `make web-test`.

## Done when

Tests pass, phone apply works as before, `changelog.d/` fragment, HANDOFF row checked.
