### Changed

- Library: the actions for selected books now float at the bottom of the
  window for as long as books are selected, instead of replacing the toolbar at
  the top of the page. The page's own toolbar stays where it is.
- Library: right-clicking one of several selected books offers every selection
  action for all of them, in the grid and the table. Ticked checkboxes open the
  menu too.
- Library: selected books can be added to a playlist. The playlist dialog now
  says when adding worked or failed.
- Library: Delete Selected's question now says the books go to the trash, that
  their files stay on disk and where to restore them.

### Fixed

- Administrators could not use Delete Selected, Restore Selected, the
  collection controls or a retired version's restore: the page looked for each
  permission by name, and the server lists only `core:admin` for an
  administrator.
