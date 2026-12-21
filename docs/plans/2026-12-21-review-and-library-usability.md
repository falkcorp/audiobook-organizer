<!-- file: docs/plans/2026-12-21-review-and-library-usability.md -->
<!-- guid: 98ba136c-b7a4-419f-bf35-9410aafdbaa9 -->

# Make the review and library pages workable

Status: **evaluation + fix list.** Fixes land as narrow PRs in the order of §5.

## 1. The ask (owner, 2026-12-21)

> What's the point in having this if you won't let me manually search from here to find
> the series and match it up, or retry an automatic search? [...] the review windows
> just seem to be so lacking in the common features you would expect [...] do a full
> evaluation of the web interface and the methods to interact and how you would want to
> interact and the options you would want available to you.

Screenshot: Review > Metadata, chip "6,099 no candidates", eight *Shadow Slave* volumes
each showing "No candidates cached". Clicking a row expands a "Current" panel with the
book's info and file path, and **no action at all**: no search, no retry, no open book.

## 2. Direction (confirmed)

The owner's read is right, and it is what the unified review queue plan
([`2026-12-20-unified-review-queue.md`](2026-12-20-unified-review-queue.md), decision D2)
already says:

- **The queue** shows only what needs a decision now, every card with its reason.
- **The specific pages** (Metadata, Dupes, Queue, Authors & series, Repairs, Library)
  stay as full views: every row, every filter, every action.

This doc is about the second half. A full view is only useful if every row can be acted
on from where it is. Today most rows can't.

## 3. The rule every list should follow

A reviewer looking at a book anywhere should be able to do the obvious next thing
**from that row**, without leaving for another page and finding the book again:

| Verb | What it does | Why it's expected |
| --- | --- | --- |
| Open book | Book page, new tab on ctrl/cmd-click | Every list app links its rows |
| Search metadata | Manual search with your own title/author/ASIN, pick, apply | The only fix for books whose tags are the problem |
| Retry search | Refetch candidates for this book now | Providers change; transient failures happen |
| Other candidates | See every ranked candidate, not only the top pick | Top pick is often the wrong edition |
| Edit | Change fields by hand | When no provider has it |
| No match / keep as is | Stop asking about this book | Otherwise it is in the queue forever |
| Copy path / id | Clipboard | Debugging, shell work |

Plus the lane's own verbs (Apply / Reject / Skip, Keep A / Keep B, Approve / Reject).

All of these exist somewhere in the app already (Book page, Library bulk toolbar,
`MetadataSearchDialog`, `markNoMatch`, `batchFetchCandidates`). The problem is reach,
not missing backends.

**Design choice:** one shared row-actions menu component (`BookRowMenu`, a ⋮ button),
driven by one action list. Every lane and list renders the same menu for a book. The
later right-click menu (§6) is the same list opened from `contextmenu` instead of a
click, so building the ⋮ menu now is the groundwork, not a detour.

## 4. Evaluation, surface by surface

Checked by reading the code on `main` e171293 (the live UI could not be driven from
here: the Chrome extension was not connected). "Missing" means not reachable from
that row.

### 4.1 Review > Metadata (`CompareSpine`, `QueueRail`, `CandidatesCard`, `ActionBar`)

Has: Apply / Reject / Skip on matched rows; bulk Apply / Skip / "Search again (N)" for a
selection; rail chips as filters; review level slider; stale refetch for all; in
**Candidates** view mode only, a per-book card with every ranked candidate and a
"Search again" box.

Missing / broken:

1. **No-candidate rows have no action** in Compact or Two-column view, collapsed or
   expanded (the screenshot). The rail's own row list has a search button, but the
   main list doesn't. *Being fixed in thread "Add manual and retry search to review
   rows".*
2. **No way to open the book** from any metadata row. Title is plain text.
3. **Matched rows can't search or retry.** If the top pick is wrong, the only path is
   Reject, then wait for nothing. "Other candidates" and "Search again" exist only in
   the third view mode, which nothing points to.
4. **No-candidate rows can't be closed out.** Reject (which calls `markNoMatch`) only
   shows on rows that have a candidate; a no-candidate row can only be skipped, which
   lasts for the session, so it is back next visit.
5. **No hand edit** from the row.
6. **No keyboard.** The Dupes lane has j/k/a/b/d/m/? shortcuts; Metadata has none, and
   it is the lane with the most rows (14,095 matched).
7. **Rail chips are hard to read.** About twenty chips in two unlabeled groups, some
   counting the same books twice ("6,099 no candidates" and "6,099 asked, nothing
   found"). Needs grouping with headings: *Needs you* / *Waiting* / *Done*.
8. **Series-shaped problems are handled one book at a time.** Eight *Shadow Slave*
   volumes fail the same way; there's no "search this series" that searches once and
   lets you assign volumes. (Selecting them and using "Search again" works today, but
   re-asks with the same bad tags.)

### 4.2 Review > Dupes (`DupesSpine`, `DupesClusterSpine`)

Has: Keep A / Keep B / Not duplicates, Compare drawer (audio samples, file info),
cluster view with link-as-versions, keyboard shortcuts, bulk actions for all filtered.

Missing: **search metadata** on a side (each side's title already links to its book) (dupes are often "same book, one side has junk
tags", fixing the tags would end the pair); link-as-versions on a single pair (phone has
it, desktop pair rows don't).

### 4.3 Review > Queue (regroup, `RegroupSpine`)

Has: Approve / Reject / Abandon, bulk approve/reject by kind, filters.

Missing: open the book(s) a hold is about; no keyboard.

### 4.4 Review > Authors & series, Repairs

Reasonable already: edit canonical name, merge, split, rename, open books popover,
per-row apply in Repairs. Missing: open an author or series page from a group row
(minor). No change planned now.

### 4.5 Library, Book page, Series, Authors, Works

Library has the most complete action set (bulk toolbar: fetch, search metadata, review,
organize, combine, merge as versions, tag, delete). Book page has edit, search, rescan,
versions, outcomes.

Each Library row has its own ⋮ menu, but a thin one: the grid card offers Edit, Manage
Versions, Fetch Metadata, Parse with AI, Delete; the list view only Edit and Delete.
Missing from both: manual metadata search (only through select-then-toolbar), retry
search, no match, copy path. No context menu anywhere in the app (no `onContextMenu`
handler exists).

### 4.6 Phone (`/books/m`)

- **Apply:** Apply, Skip, No match (same call as desktop Reject), and "Other matches",
  which opens the book screen with its search box. Gap: that screen made you tap
  Search before showing anything.
- **Review:** Approve / Reject / open. Fine.
- **Dupes:** Keep A / Keep B / Not duplicates / link versions; each side opens its book.
  Nothing missing.

## 5. Fix list, in order

Priority is what the owner hits most: metadata apply first (tier 1 core metadata,
near-term priority), then the rest of the review lanes, then library and phone.

| # | Fix | Where | Size | Owner |
| --- | --- | --- | --- | --- |
| 1 | Manual search + retry search on no-candidate rows, every view mode | Metadata lane | M | done, #5550 |
| 2 | Shared `BookRowMenu` (⋮): Open book, Search metadata, Retry search, No match, Copy path, Copy id | new `components/common/` | M | done, #5552 |
| 3 | Menu on Dupes pair sides and Queue hold members | Dupes, Queue lanes | S | done, #5552 |
| 4 | Menu on every Metadata row (open book, no match on no-candidate rows, copy) | Metadata lane | S | done, #5553 |
| 5 | "Every candidate" in place on compact (expanded) and two-column rows | Metadata lane | M | done, #5556 |
| 6 | Metadata keyboard: j/k, a apply, r reject or no match, s skip, x select, Enter expand, / search, Shift+R retry, o open, ? help | Metadata lane | M | done, #5555 |
| 7 | Rail chips grouped under headings: Needs review / Failed / Waiting or done | Metadata rail | S | done, #5559 |
| 8 | Phone "Other matches" lists the matches on arrival | `/books/m/apply` | S | done, #5558 |
| 9 | Phone Dupes: open either book | `/books/m/dupes` | - | already there |
| 10 | Library rows: one shared ⋮ menu (Library items + shared ones), grid and list alike | Library grid/list | S | done, #5557 |
| 11 | Series search: search once for a series, assign volumes | Metadata lane | L | [TASK-01](../agent-tasks/review-usability/TASK-01-series-search.md), HANDOFF 28a |
| 12 | Right-click opens `BookRowMenu` everywhere | all lists | M | in progress: [right-click plan](2026-12-21-right-click-menus.md) |

Each row is its own PR, merged and deployed under the standing rules.

## 6. Later: right-click menus

Owner wants right-click on any row to show its actions. Plan: `BookRowMenu` takes an
anchor position as well as an anchor element; lists add `onContextMenu` that prevents
the browser menu and opens it at the pointer. Keep the browser's menu on text inputs
and links (shift+right-click always gives the browser menu). Filed as a todo fragment.
Built from 2026-12-21: design, holes and per-page inventory in
[`2026-12-21-right-click-menus.md`](2026-12-21-right-click-menus.md).

## 7. Test strategy

- Vitest per component: menu renders the right items per row state; each item calls the
  right API; title links go to `/books/library/:id`.
- Keyboard: one test per shortcut, plus "keys do nothing while typing in an input".
- No backend changes for #2-#10; all routes exist.

## 8. Rollback

Pure frontend, no data or schema change. Revert the PR.
