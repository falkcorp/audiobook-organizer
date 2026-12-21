- [ ] **UI-RIGHTCLICK** Right-click menus across the app (owner ask 2026-12-21). Design,
      holes and inventory: `docs/plans/2026-12-21-right-click-menus.md`.
  - [x] PR 1: shared `useContextMenu` hook (Shift+right-click, text fields, links and
        selected text keep the browser menu; keyboard menu key anchors to the row) and
        every book row with a ⋮ menu: Library table + grid, Metadata, Dupes, Regroup.
  - [x] PR 2: book lists outside Library (Author detail, Series books, Collection and
        Playlist detail) get ⋮ and right-click. Works rows are works, not books: none.
  - [x] PR 3: Activity job rows, Authors and Series list rows (generic `ContextMenu`).
  - [x] PR 4: Users/invites, Collections, Playlists, Book detail file rows, Trashed
        versions.
  - [ ] Move `useContextMenu`/`ContextMenu` into `@mediacore/ui-kit`, then give the
        ui-kit File browser rows a right-click menu (include/exclude/copy path). The
        browser lives in ui-kit, which can't import from web/.
