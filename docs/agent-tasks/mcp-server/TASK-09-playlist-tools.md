<!-- file: docs/agent-tasks/mcp-server/TASK-09-playlist-tools.md -->
<!-- guid: 352a8d7a-8e99-4ef7-ad04-f79e75aa2a6b -->

# TASK-09: playlist tools

**Model:** Sonnet · **Effort:** M · **Topic:** `mcp-playlists` · Needs TASK-02. Start with [README.md](README.md).

## What exists (verify)

`internal/server/handlers/playlists.go`: `CreatePlaylist`, `UpdatePlaylist`,
`AddBooksToPlaylist`, `RemoveBookFromPlaylist`, `ReorderPlaylist`, `mutatePlaylist` (retries on a
version conflict), `validatePlaylistCreate`. Types: `static` and `smart` (the app's name for
dynamic). Names are unique across **all** users.

## Build

1. Move create and mutate out of the handlers into functions the tools and handlers share.
2. `save_playlist`: `name`, then `books` (fixed) **or** the filters of `find_books` or `query`
   (dynamic), plus sort and limit. Reuse TASK-03's filter-to-query code, so "find" and "save
   that" can never differ. Updating needs `playlist` (id or name); a create with a name already
   used by the caller says so instead of overwriting.
3. **Evaluate a dynamic playlist once on save** and store the result, for the web create route
   too. The Audiobookshelf side serves the stored member list
   (`handlers/abs/playlists.go`), which is empty until someone opens the playlist in the web
   app. Answer with the count and the first 10 titles. A query that matches nothing is saved
   with a clear note.
4. `change_playlist_books`: `add`, `remove`, `move` on a fixed playlist. On a dynamic one, refuse
   and point at `save_playlist`.
5. Every book is resolved through the caller's library. The web routes accept unknown and hidden
   ids today: make them refuse as well.
6. A name taken by another person: "that name is not available", nothing more.
7. Group Playlists, permissions `playlists.create` and `library.view`.

## Tests

"Unread sci-fi" end to end, then read back through the Audiobookshelf route; two users; name
taken; hidden id refused; two changes at once both land; `playlists.create`-only key sees no
playlist tool (it cannot see books) and the message in `whoami` says why.
