<!-- file: docs/agent-tasks/contributor-dupes/TASK-03-publisher-variants.md -->
<!-- guid: 4e2917f2-a388-4561-91e9-e4734cd947eb -->

# TASK-03: publisher spelling variants

**Model:** Sonnet · **Priority:** P3 · **Effort:** M · **Topic:** `publisher-variants`

> **Built 2026-12-22, differently from the plan below.** The owner asked for a shared
> record per publisher, so there is one (`publisher:`), and it owns its old spellings
> instead of a separate alias table. See
> [the decision](../../decisions/2026-12-22-publisher-records.md).

Read [README.md](README.md) first. Do after TASK-01 (same view pattern).

## Why a merge, not a list

A book edition has one publisher. What's wrong on prod is 102 groups of spellings over
10,889 books (Tantor Audio / Tantor Media / Tantor Media, Inc. / Tantor; Podium Audio /
Podium Publishing; Blackstone ×3). A list field would not fix any of that.

## Build

1. **Scan** `books.dedup.publisher-scan` (ReadOnly): group distinct `Book.Publisher`
   strings by a fold (lowercase, strip punctuation, drop trailing
   audio/audiobooks/publishing/publishers/inc/llc/ltd/media/studios), seeded with
   `internal/authority` `ref_pub:` variants. Each group: strings, book counts, suggested
   display (the `ref_pub` display when present, else the most used). Cache key
   `publisher-duplicates`, `Cache: s.dedupCacheSink()`.
2. **Rename** `books.dedup.publisher-merge` `{from: [strings], to: string}`: rewrite
   `Book.Publisher` on every matching book, journal for undo, worker pool by book id,
   normal write-back path. Placeholders ("Unknown", "N/A") become empty, not a publisher.
3. **Prevent:** apply and import pass the publisher through the same fold and map it to
   the merged name (store a small `publisher_alias:` table written by step 2).
4. **UI:** `view=publishers` in the Authors lane.
5. Join the **Fix metadata and tags** group (scan `CheckOnly`, merge `NeedsInput`).

Out of scope: publisher as its own entity with ids. Revisit only if the owner asks.
