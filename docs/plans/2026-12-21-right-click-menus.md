<!-- file: docs/plans/2026-12-21-right-click-menus.md -->
<!-- guid: 5d931544-7738-45f7-81f9-f5d4dd153ad2 -->

# Right-click menus across the app

Status: **done** (2026-12-29). The hook and the generic menu live in `@mediacore/ui-kit`.
Todo: `UI-RIGHTCLICK`. Parent plan: `2026-12-21-review-and-library-usability.md` row 12.

## 1. The ask (owner, 2026-12-21)

Take over the right-click wherever it makes sense and offer in-app actions for the
page or item under the pointer, the way Google Drive and the AWS console do.

## 2. Design

- **One hook, caller-owned items.** `useContextMenu<T>()`
  (`core/web/packages/ui-kit/src/components/contextMenu/useContextMenu.ts`) returns
  `openAt(event, target)` for `onContextMenu`, plus `menuProps` to spread onto an MUI
  `<Menu>`. The hook decides *whether* and *where*; the caller decides *what*. A book
  row passes the control to its existing `BookRowMenu` (`context` prop), so right-click
  and ⋮ show the same items with the same handlers. No second list of verbs.
- **Rows that are components** (grid card, Metadata row, Dupes side, Regroup member)
  hold their own control. **Rows that are inline JSX** (the Library table) keep one
  control for the list and render one `BookRowMenu hideButton` for the row last
  right-clicked, keyed by book id.
- **The target is kept after close**, so a dialog the menu opened (Search metadata)
  stays mounted when the menu closes.

## 3. Holes found in the idea, and what was done

| Hole | Fix |
| --- | --- |
| Taking over right-click hides "Inspect", "Save image as", spelling, Paste | Shift+right-click always gives the browser menu; every right-click menu ends with a line saying so |
| Text fields lose Paste / spelling | `input`, `textarea`, `select`, `contenteditable` keep the browser menu |
| Links lose Open in new tab / Copy link | Real links (`a[href]`) keep the browser menu. Rows are click targets, not links, so `BookRowMenu` gained **Open in new tab** |
| User selected text in a row to copy it | A non-empty selection inside the row keeps the browser menu |
| Keyboard users (menu key, Shift+F10) get a menu at the page's top-left: the browser reports 0,0 or button 0 | Keyboard-opened menus anchor under the row instead of the pointer |
| Right-clicking elsewhere while our menu is open hits MUI's invisible backdrop and shows the browser menu for nothing | The backdrop's right-click closes ours and replays the click on the element underneath, so the next row's menu opens in one click |
| Row inside a row (book inside a dupe cluster) | Innermost handler wins (`stopPropagation`) |
| Right-click inside the open menu bubbling to the row | The menu stops it |
| A row with no book (missing side in Dupes, unmatched Regroup file) | No handler: browser menu |
| Some element must keep the browser menu (a log viewer, a code block) | `data-native-contextmenu` on it or an ancestor |
| Multi-select: should right-click act on the selection like Drive? | Yes in the Library since 2026-12-24 (owner ask): right-click on one of several selected books offers the selection bar's actions for all of them (`selectionActions.ts` feeds both). A book outside the selection keeps its own menu and the selection does not change |
| iOS Safari fires no `contextmenu` on long-press | Phone admin app (`/books/m`) keeps its own tap UI. Android Chrome long-press does fire it, and gets the same menu |
| Background (empty page) menus like Drive's "New folder" | Not built: no page has page-level verbs worth it that aren't one click away in the toolbar. Revisit per page |

## 4. Inventory and PR order

| # | Surface | Items | PR |
| --- | --- | --- | --- |
| 1 | Library table rows, Library grid cards | `BookRowMenu` + library extras (Edit, Versions, Fetch, Parse, Delete) | PR 1 |
| 2 | Review: Metadata rows (compact + two-column), Dupes pair sides, Regroup members | `BookRowMenu` with the lane's overrides | PR 1 |
| 3 | Book lists outside Library: Author detail, Series books, Collection / Playlist detail | `BookRowMenu` plus Remove from collection / playlist (these had no ⋮: both added, via `useBookListMenu`). Works rows are works, not books, and have no actions | PR 2 |
| 4 | Activity operation rows | The row's own buttons under the same predicates: details, refresh, retry, finish, copy link / summary, discard, cancel. Group rows keep the browser menu (their id names no record) | PR 3 |
| 5 | Authors, Series list rows (and the books shown when a row is expanded) | Open author page / new tab, show books, select, rename, aliases, split, copy name, delete (only where the row offers it) | PR 3 |
| 6 | Users and invites, Collections, Playlists list rows | The row's own buttons under the same conditions, plus copy username / email, open / open in new tab. Users-page extension row actions are components, not verbs, so they stay on the row only | PR 4 |
| 7 | Book detail file rows, Trashed versions | File rows: file info or relocate (what the click does), select, copy path. Versions: open book, restore, purge, retry purge, hard delete, each keeping its confirm() | PR 4 |
| 7b | File browser entries (the page and the folder pickers) | Open folder, Open in new tab (the page only), Copy path, Include in / Exclude from scan. The hook and `ContextMenu` moved into ui-kit for this | PR 5 |
| 8 | Repairs rows, all three views | Open book / new tab, details, select, copy title / book id. Not the owner's Apply: it writes, so it stays behind its own button | PR 5 |
| 9 | Trashed books in the Library | Open book / new tab, Restore, Discard progress and purge (asks first), copy. Not "Purge now": it deletes for good without asking | PR 5 |
| — | Author, series, narrator and publisher duplicate groups, AI scans, Works | None: these rows are groups or works, not one item, and every action is already a visible button on the card | none |
| — | Phone app, settings forms, dialogs | Browser menu (forms are text fields; phone has tap UI) | none |

Rule for every row: the right-click menu offers **only** what the row already offers
(⋮, icon buttons, row click), so there is one code path per verb.

Non-book rows use the generic `ContextMenu` (items built by the page from its
own handlers). It imports react, react-router and MUI only, so the Activity frame
(bound for core) and ui-kit's own File browser can use it.

## 5. Test strategy

Vitest: `useContextMenu.test.tsx` covers open, each keep-browser-menu rule, keyboard
anchoring and the ⋮ path; existing `BookRowMenu`, Library and spine suites run as before.

## 6. Rollback

Each PR is UI-only. Revert the PR; rows fall back to the browser menu and ⋮ still works.
