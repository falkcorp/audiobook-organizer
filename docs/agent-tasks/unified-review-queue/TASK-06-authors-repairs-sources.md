<!-- file: docs/agent-tasks/unified-review-queue/TASK-06-authors-repairs-sources.md -->
<!-- guid: 42948821-706f-4d5c-b91b-f8bcdfcfbcd5 -->

# TASK-06: Authors & series and Repairs sections

**Model:** Sonnet · **Priority:** P3 · **Effort:** M · **Topic:** `inbox-authors-repairs`

Needs TASK-03. Can run beside TASK-05 (different folders; both touch `sections.ts`, so
rebase the second one).

## Build

1. Server: add `authors` and `repairs` sources to the summary (TASK-01's `Source`
   interface). Authors = pending author + series duplicate groups (what
   `getAuthorDuplicates()` / `getSeriesDuplicates()` list). Repairs = fixers with a plan
   ready for approval (what `listRepairFixers()` reports). Reuse the existing store reads;
   no new scans.
2. Authors card: the names in the group, book counts, canonical pick. Merge (confirm)
   calls `api.mergeAuthors` / `api.mergeSeriesGroup` and follows the run; Open goes to the
   Authors lane with `?author=`.
   Reasons (plan §4.5): why these names look like one person (same Audible author id,
   same name after normalising, shared books) and any doubt (different ids).
3. Repairs card: fixer name, row count, "Open in Repairs" only (no inline apply in v1), with the
   fixer's own description of what it found and why it proposes the fix.

## Tests

Summary counts match the lists; merge confirm; repairs card links with `?fixer=`.
`go test ./internal/server/handlers/review/ -race`, `make web-test`.

## Done when

Tests pass, `changelog.d/` fragment, HANDOFF row checked.
