### Fixed

#### Tag write-back: `rename: false` no longer renames the files

`POST /api/v1/audiobooks/{id}/write-back` read `rename: false` as "not set", so
with `auto_rename_on_apply` on it renamed the book's files anyway. An explicit
`false` now writes tags only. A request that leaves `rename` out still follows
the setting.
