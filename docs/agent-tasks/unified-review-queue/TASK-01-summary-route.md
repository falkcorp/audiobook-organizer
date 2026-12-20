<!-- file: docs/agent-tasks/unified-review-queue/TASK-01-summary-route.md -->
<!-- guid: 702062a1-ca06-437e-bb70-3f93a1de1fe7 -->

# TASK-01: `GET /api/v1/review/summary`

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Topic:** `review-summary`

Read [README.md](README.md) and the plan §4.2 first.

## What exists (verify)

- `/review/count` (`internal/server/handlers/review/handler.go`, `GetReviewCount`):
  counts `review_queue` rows only.
- Metadata snapshot query: `GET /audiobooks/metadata/cache/review`
  (`metaCacheH.GetCacheReviewResults`, wired in `internal/server/wire_library_routes.go`).
  view=page returns `total_count` and `facets` from one evaluation of the snapshot.
- Dedup list: `GET /dedup/candidates` (`internal/server/wire_dedup_routes.go`).
- Route manifest: `internal/server/legacy_manifest.go`; `legacy_manifest_test.go` and
  `legacy_manifest_gin_crosscheck_test.go` fail if a gin route has no row.

## Build

1. A small `internal/server/handlers/review/summary.go` with a `Source` interface:
   `ID() string`, `Count(ctx) (SectionCount, error)`. `SectionCount{Actionable, Total int;
   State string; Reason string}`. States: `ok`, `disabled`, `unavailable`.
2. Sources in this task:
   - `metadata`: the **same filter** as the phase 0 phone screen (sort=confidence;
     hide applied, owner-rejected, no_match, runtime-flagged, multi-book; reviewable
     bucket). Extract that filter into one Go function the snapshot handler and this
     source both call, so the count can never disagree with the list. Read the count from
     the snapshot evaluation; never walk all books per request.
   - `needs_attention`: `review_queue` rows in `needs_attention` + books in the metadata
     `failed_apply` chip.
   - `regroup`: pending `review_queue` rows.
   - `dupes`: always `{state:"disabled", reason:"dupes_section_off"}` for now (TASK-07
     fills it).
3. Each source runs with its own 5 s timeout, in parallel (`errgroup`, limit = number of
   sources). A failed source answers `state:"unavailable"`; the route still answers 200.
4. Cache the whole answer for 60 s per audience (owner vs others). Invalidate on the
   existing cache-clear events if there's a hook for them (dedup merge job clears list
   caches; check `books.dedup.candidate-merge`), otherwise 60 s is fine.
5. Audience: go through the same resolver the list routes use. A book hidden from a user
   must not be counted for that user. Test it.
6. Route: `GET /api/v1/review/summary`, `library.view`, add the manifest row, the
   wire-contract golden if the response type is in it, and `docs/reference` if routes are
   listed there. Add `getReviewSummary()` + types to `web/src/services/api.ts`.

7. Define the shared `Reason` type (`{code, text, facts}`, plan §4.5) in Go and in
   `web/src/services/api.ts`, next to the summary types, so every source in later tasks
   uses one shape. If the dupes fix PR already added one, reuse it.

## Tests

Counts equal the list totals for the same data (metadata and regroup); a source error
gives `unavailable` and 200; cache hit within 60 s; audience filter. `go test
./internal/server/... -run 'Summary|LegacyManifest' -race`, `make ci`.

## Done when

Tests pass, `changelog.d/` fragment, row checked off in `HANDOFF.md`.
