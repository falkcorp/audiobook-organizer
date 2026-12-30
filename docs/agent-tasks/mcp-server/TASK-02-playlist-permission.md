<!-- file: docs/agent-tasks/mcp-server/TASK-02-playlist-permission.md -->
<!-- guid: 112e83a0-d366-41e4-a7f7-64e56deed39c -->

# TASK-02: playlist routes check `playlists.create`

**Model:** Opus · **Effort:** M · **Topic:** `playlist-permission` · Start with [README.md](README.md).

## The gap (verify first)

In `internal/server/wire_library_routes.go` only `GET /playlists` has `s.perm`. Create, update,
delete, add, remove, reorder and materialize need only a signed-in caller (`pAuth` in
`legacy_manifest.go`), and `playlists.create` is enforced nowhere. An API key limited to
`library.view` can therefore write its owner's playlists.

## Build

1. **Give viewers the permission first**, in the same PR, so nobody loses anything:
   `viewerPermissions` (`internal/auth/seed.go`) and `headSeedAtoms["viewer"]`
   (`internal/books/identity_declarations.go`). Update the role table in
   `docs/specs/platform-core/05-rbac.md`.
2. **Check what an existing install gets.** A changed `DefaultGrants` may not reach a role that
   is already stored. Read how core applies them and prove it with a test that boots a store
   seeded by the old build. If the stored viewer role does not gain it, stop and write down the
   options in the PR: do not gate the routes yet.
3. Gate the seven write routes with `s.perm(auth.PermPlaylistsCreate)`, and the two read routes
   (`GET /playlists/:id`, `export.m3u`) with `library.view`. Update the manifest rows and
   `rbacreach` data.
4. The Audiobookshelf playlist routes (`handlers/abs/playlists_write.go`, `playlistWriter`) must
   check the same permission, or a viewer's app and the web disagree.
5. Existing narrow keys: a key without `playlists.create` stops writing playlists. That is the
   fix; say it in the changelog fragment.

## Tests

Per route: viewer 2xx, `library.view`-only key 403, `playlists.create` key 2xx, custom role
without it 403. The old-store upgrade test of step 2.
`go test ./internal/server/... ./internal/auth/... ./internal/books/... -run 'Playlist|Seed|Reach|Manifest|Atom'`.
