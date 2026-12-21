<!-- file: docs/plans/2026-12-21-share-hidden-books.md -->
<!-- guid: 0c1f4f3e-5d0b-4f8e-9a51-3b7f2d6c8e14 -->

# Share hidden books with chosen people (plan, 2026-12-21)

**Owner's ask (2026-12-21):** mark books explicit and hide them from every account except
admins and his own; then let him pick who may see which hidden book ("user A sees books 1
and 3, user B sees 2 and 3, user C sees all three").

## What already exists (PRs #5377, #5379, #5383)

- `Book.HiddenFromOthers`: only the owner (whoever holds `users.manage`, i.e. admins) sees it.
- `Book.Explicit`: hidden from other users unless the user turned on "Show explicit
  content" (`content.show_explicit`, a per-user preference **the user sets themselves**).
- Three audiences (`internal/audience`): Everything (owner), Explicit, Clean. Every
  library-wide view (lists, counts, facets, authors, series, filter data, search, ABS
  caches) is built once per audience.

So the "easy start" the owner described is already live, with one gap: any user can turn
explicit content on for themselves.

## Gaps found reviewing it (adversarial pass)

1. **Self opt-in.** The owner wants explicit books hidden from everyone but admins. Today a
   user flips their own switch. Fix: a per-user **"May see explicit books"** setting only
   the owner can change (`content.explicit_allowed`). The user's own switch still exists but
   only takes effect when allowed (lets an allowed user hide explicit books for themselves).
   Existing opt-ins without an owner allow stop showing explicit books (fail closed).
2. **No per-person access.** Nothing lets one non-owner see one hidden book.
3. **Merges drop visibility.** `merge.MergeBooks` keeps the survivor's flags only. Merging a
   hidden or explicit copy into an unflagged survivor makes the book visible to everyone.
   Fix: the survivor takes the most restrictive flags of the group (hidden if any copy was
   hidden, explicit if any was explicit) and the intersection of the hidden copies' share
   lists.

## Design

- **`Book.SharedWith []string`**: user ids that may see this book even though it is hidden
  or explicit. A share overrides both flags for that user only (the owner chose that
  person). It never affects anyone else.
- **Audience becomes `{Class, Viewer}`.** `Class` is Everything / Explicit / Clean as today.
  `Viewer` is the user id, set **only** when at least one book is shared with that user, so
  users with no shares keep sharing the per-class caches. Caches change from `[3]T` arrays to
  maps keyed by audience; the key count is bounded by 3 + the number of users with shares.
- **Share index** (`audience.SharedViewers`): the set of user ids named in any book's
  `SharedWith`, read with a 30 s TTL and dropped on every visibility write, so the resolver
  can tell whether a user needs their own view without a scan per request.
- **One rule.** `Allows(book)`: owner sees all; a share for this viewer shows it; otherwise
  the class rule. The store filter gets `SharedWithViewer` and the three copies of the
  exclusion rule (store, `service_types.go`, `service_query.go`) collapse into one
  `database.AudienceExcludes`.
- **API.** `POST /api/v1/audiobooks/audience` gains `share_with` and `unshare_with` (user
  ids, add/remove). `GET /api/v1/audiobooks/:id` already returns the flags for the owner;
  `shared_with` joins them (owner only). Users admin gets `explicit_allowed`.
- **UI.** Visibility menu: "Share with..." opens a user checklist (book page and Library
  selection). Users page: "May see explicit books" switch. Library switch is greyed out for
  users without the allow.

**Owner decision (2026-12-21, card):** only the owner decides who may see explicit books
(gap 1 fix above, PR 2).

**Accepted, not fixed:** a user who can see a shared book receives its `shared_with` list,
which holds opaque user ids (not names; only the owner can list users). Hiding it would mean
redacting every book response for non-owners.

## Leak checklist (every surface must use the viewer-aware rule)

Web: list, count, search, facets, author and series lists and counts, single-book routes
(middleware 404). ABS: items, search, filter data, authors, series, collections, playlists,
item by id, Lissen endpoints. Revoking a share: per-class caches are untouched; the viewer's
own cache entry is dropped on the next write (same 30 s to 5 min lag as a hide today).

## PRs

1. Model + enforcement: `SharedWith`, viewer audience, share index, store filter, web + ABS
   caches keyed by audience, API share fields. Tests: viewer sees shared hidden/explicit
   book, other users don't, counts/authors/series match, cache keys separate.
2. Owner-controlled explicit permission.
3. UI: Share with dialog, users page switch.
4. Merge carries the most restrictive visibility.

Rollback: each PR reverts alone; `SharedWith` is an additive field (old binaries ignore it,
so a rollback hides shared books from their viewers again, which is fail closed).
