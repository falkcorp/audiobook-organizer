<!-- file: docs/plans/2026-12-29-mcp-server.md -->
<!-- guid: a5726a69-a7f1-4d97-b8e9-4d1046ec5ed0 -->

# An MCP server for the organizer

Status: **design, no code yet.** The tasks are in
[`docs/agent-tasks/mcp-server/`](../agent-tasks/mcp-server/README.md). Checked on `main`
`9a188c4d`.

## 1. The ask (owner, 2026-12-29)

- "Basically it should be able to do a lot of what a user can do through the api without
  all the hassle of knowing all the APIs." **This is the test for which tools exist.**
- Point AI sessions at it, and let other people use it for different things.
- "RBAC like everything else."
- Create playlists and dynamic playlists, edit book info, import books, mark books read or
  unread, rate books, "and other useful things".

It started from one question: can I get a list of every book I have read?

## 2. Reading history today

There is **no export**. The data is there:

| What | Where |
| --- | --- |
| Finished, in progress, abandoned, percent, last activity | `UserBookState`, key `ubs:<user>:<book>`, per user (`internal/books/store/store.go`) |
| Date finished | `UserBookState.FinishedAt`. Books finished before 2026-09-13 have no date unless finished again |
| Position in the book | `upos:<user>:<book>:<segment>` |
| Books read but not in the library | `mlist:elsewhere:<id>`, from a master-list import |
| Listening sessions, time per day | Not stored. The Audiobookshelf stats routes answer empty on purpose (`handlers/abs/stats.go`) |

The closest thing today is `GET /api/v1/me/finished`: pages of book **ids**, with no title or
author. In the web app, the library search `read_status:finished` shows the list on screen.
`GET /api/v1/metadata/export` holds book details and no reading data.

Reading the database directly is not an option while the app runs: Pebble allows one
process at a time.

So the export is its own small task (TASK-01), useful with or without MCP. The MCP tool
calls the same code.

## 3. Why MCP and not just the API

| Option | For | Against |
| --- | --- | --- |
| **API as is** | Exists | About 450 routes. An AI must know which ones to chain, and a chat app on a phone cannot call it at all |
| **OpenAPI document plus a generic client** | One source for every route | `audiobook-organizer openapi` writes **zero paths** for books today: the routes are gin routes with no schemas. Typing them all is far more work than this plan, and the result is still one tool per route |
| **A CLI or a skill file** | Cheap, no new surface | Works only where there is a shell and network access. No phone or web chat, and hard to hand to other people |
| **MCP** | One address works in Claude on web, desktop, phone and Claude Code, and in other clients. Tools are found automatically, and each is a whole job | One more surface to secure and keep in step |

**Decision: MCP, about 20 job-sized tools, over the same code the API uses.** A generic
"call any route" tool is rejected: it would bring back the hassle the owner wants gone, and
every permission review would have to cover every route.

## 4. Holes found in review, and what the design does

1. **Signing in through Cloudflare gives the full account.** An Access sign-in carries every
   permission of the person's roles (`cfaccess/extension.go`: "never raises the user's
   checker", and never lowers it). An AI connected as the owner would be an admin.
   *Design:* MCP exposes only its own tool list. It has no delete, merge, purge, settings,
   user, key or bulk-job tool, so no role can reach those through it. Each person can also
   switch off groups of tools for themselves (§6).
2. **One Access application would let the AI's token reach the whole API.** Turning on
   Cloudflare's Managed OAuth for the existing application gives the AI client a token that
   is good for every route. *Design:* a second Access application for the MCP path only.
   It has its own audience tag, and the server accepts only one tag today
   (`NewCFAccessVerifier`), so TASK-05 adds a second one that is valid **only** on the MCP
   path and never counts as the owner's verified sign-in.
3. **Playlist writes check no permission today.** `POST`/`PUT`/`DELETE /playlists…` need only
   a signed-in caller, and `playlists.create` is enforced nowhere. A key limited to
   `library.view` can create playlists now. "Playlists only" keys would mean nothing.
   *Design:* TASK-02 gates the routes and gives `playlists.create` to the viewer role, so
   people keep what they can do now and a narrow key becomes really narrow.
4. **Ratings are not per user.** `user_rating_*` is one set of values on the book itself, and
   changing it needs `library.edit_metadata`. With several people the last rating would win.
   *Design:* per-user ratings come first (TASK-08), then the tool.
5. **Marking an old book read dates it today.** `SetUserBookState` stamps "now" when no date is
   sent. An AI marking 200 old books would destroy the reading history it was asked for.
   *Design:* `mark_books` takes `finished_on`. With none given, the answer says which date was
   used.
6. **A new dynamic playlist is empty in Audiobookshelf apps** until someone opens it in the
   web app: the ABS side serves the cached member list, and only opening it fills the cache.
   *Design:* `save_playlist` evaluates it once on save and returns the count and first titles.
7. **Playlists accept any book id**, including one that does not exist or is hidden from the
   caller. *Design:* tools resolve every book through the caller's own visible library first.
8. **History does not say who made an edit.** `MetadataChangeRecord` has no user.
   *Design:* add `actor` and `via` fields (TASK-10), for the web app as well.
9. **A preview is not a human approval.** The same AI can call preview and then apply. The
   real stop is the client's own "allow this tool?" prompt, plus undo. *Design:* write tools
   carry correct read-only and destructive hints so clients ask; apply takes a one-time id
   from the preview, so what is applied is exactly what was shown; the plan never claims that
   the preview is a safety gate on its own.
10. **Text from book descriptions is untrusted.** A description from a provider can hold
    instructions aimed at an AI. *Design:* descriptions come only from `get_book`, marked as
    quoted data, and never from list tools. No tool combines reading with an irreversible
    write.
11. **The title an AI sends can match several books.** *Design:* every tool takes a title or an
    id. A read tool answers with the matches. A write tool with more than one match writes
    nothing and returns the choices.
12. **Hidden books.** The existing leak test asks every `GET` route; MCP is one `POST` route, so
    the test would never see it. *Design:* a sweep that calls every read tool as a user who may
    not see the hidden book, and fails for a tool with no sweep case.
13. **The Go SDK refuses requests behind a local reverse proxy** (403 "invalid Host header")
    unless told otherwise. *Design:* TASK-03 turns that check off, because core's own
    cross-origin and authentication stages run first, and tests it with a public Host on a
    loopback connection.

## 5. How it works

- **Address:** `POST /api/v1/mcp` in the running app. `GET` and `DELETE` answer 405, as the
  protocol expects from a stateless server. No separate process.
- **Library:** `github.com/modelcontextprotocol/go-sdk` v1.9.1, stateless with JSON answers.
  Nothing to resume after a restart, and it speaks protocol versions from 2024-11-05 to
  2026-07-28. Its main dependencies are already in our module graph.
- **Code:** `internal/server/mcp`. It is books code, not core.
- **One tool, one function.** A tool never talks to the store and never builds HTTP requests
  to our own routes. It calls the same service function the web handler calls. Where the
  logic lives inside a gin handler (book edits, folder import), the task moves it into a
  function first and both call it.
- **Off by default:** setting `modules.books.mcp.enabled`.

```text
Claude (web, phone, desktop)  --> Cloudflare Access (MCP path) --+
Claude Code at home           --> inside address, API key -------+--> /api/v1/mcp
                                                                      | who is calling, which permissions
                                                                      | only the tools they may use
                                                                      v
                                                          same services as the web app
```

## 6. Who can do what

Every person connects as themselves. The server decides the tool list per request from the
caller's permissions, so a tool they may not use is neither listed nor callable.

| Group | Tools | Permission needed | Viewer | Editor |
| --- | --- | --- | --- | --- |
| Read | `whoami`, `find_books`, `get_book`, `browse`, `my_reading`, `list_playlists`, `get_playlist` | `library.view` (own reading: `books:reading`) | yes | yes |
| Mine | `mark_books`, `rate_books` | `library.view` + own data | yes | yes |
| Playlists | `save_playlist`, `change_playlist_books` | `playlists.create` | yes, after TASK-02 | yes |
| Edits | `preview_book_edit`, `apply_book_edit`, `book_history`, `undo_book_edit`, `find_metadata`, `preview_metadata_match` | `library.edit_metadata` | no | yes |
| Imports | `list_importable`, `preview_import`, `import_book`, `job_status` | `scan.trigger` | no | yes |

- **Narrow keys:** an API key holds a subset of its owner's permissions. TASK-12 adds presets:
  *Read only*, *Playlists*, *Editor*. `mark_books` and `rate_books` also need the group switch
  below, because older keys carry `books:reading` automatically.
- **Group switches per person:** in Settings, "What AI may do for me", one switch per group. It
  is the only way to narrow a Cloudflare sign-in, which has no scopes. Default: Read, Mine and
  Playlists on; Edits and Imports off until the person turns them on. The switches cannot be
  changed by an API key or through MCP.
- **Personal data stays personal.** Read marks, ratings, playlists and history are always the
  caller's. No tool takes a user name, not even for an admin.

## 7. The tools

Tested against "what a user can do, without knowing the API". Lists take `limit` (default 25,
at most 100) and `cursor`, return short rows, and always give the total.

| Tool | Answers a request like |
| --- | --- |
| `whoami` | "What can you do here?" |
| `find_books` | "Unread sci-fi under 10 hours", "everything by this author". Plain fields (text, author, series, narrator, genre, tag, read status, length, added since) plus `query` for the full search syntax |
| `get_book` | "Tell me about this book": details, chapters count, versions, my progress, my rating |
| `browse` | "Which series have I not finished?": authors, series, narrators, genres and tags, with counts |
| `my_reading` | "Every book I have read, with dates": status filter, date range, books read elsewhere, and a count of rows with no date |
| `list_playlists`, `get_playlist` | "What is on my road trip list?" |
| `save_playlist` | "Make a playlist of unread sci-fi." Fixed (books) or dynamic (the same filters as `find_books`). Creates or updates; returns the count and first titles |
| `change_playlist_books` | "Add these two, drop that one, put this first" |
| `mark_books` | "Mark these three as read last summer", "mark this unread". Up to 50 books, `finished_on` optional |
| `rate_books` | "Give it 4.5, narrator 5." Up to 50 books |
| `preview_book_edit`, `apply_book_edit` | "Fix the author on this one." Title, authors, narrators, series and number, year, language, genre, publisher, description, ISBN, ASIN. Never the file path |
| `find_metadata`, `preview_metadata_match` | "Find the right match for this book." Applied with `apply_book_edit` |
| `book_history`, `undo_book_edit` | "Who changed this? Put it back." |
| `list_importable`, `preview_import`, `import_book` | "What is waiting? Add this folder as a book." One folder, one book |
| `job_status` | "Is it done?" for jobs the tools started |

**Not in the first version:** deleting anything, merging, trash, whole-library jobs, settings,
users, sharing or hiding books, uploading files, playing audio. Deleting your own playlist
stays in the app too.

**Later, if wanted:** the review queue ("what needs me?") and collections.

### Changes: preview, undo, log

| Change | Preview | Undo | Logged |
| --- | --- | --- | --- |
| Read mark, rating | no, the answer shows before and after | call again with the old value from the answer | yes |
| Playlist | dynamic: count and first titles in the answer | call again; the answer carries the old members | yes |
| Book edit, metadata match | required | `undo_book_edit`, refused if the field changed since | yes |
| Import | required | trash the book in the app | yes |

The preview's id works once, for the same person, for 10 minutes, and only while the book (or
folder) is unchanged. It is kept in memory, so a restart just means previewing again. An edit
also writes the audio files, as in the web app; the answer says "saved, files still being
written" when that takes longer than the wait.

Every write adds an activity entry: person, tool, key name or "Cloudflare sign-in", book, and
what changed. Reads are counted, not logged by content.

## 8. Signing in

| Where | How | Needs |
| --- | --- | --- |
| Claude Code at home | inside address, `Authorization: Bearer <API key>` | nothing new |
| Claude web, phone, desktop | outside address, sign in with Cloudflare Access as usual | the Access application of hole 2, and a test (below) |
| Other people | the same, as themselves, through the invite that already lets them in | their account here |

[Claude's connectors](https://claude.com/docs/connectors/custom/remote-mcp) connect from
Anthropic's servers, so the inside address cannot work there. Custom header names need
Anthropic's approval, which rules out Cloudflare's service-token headers.
[Managed OAuth](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/managed-oauth/)
is Cloudflare's setting for exactly this kind of client.

**Not proven yet:** that Managed OAuth works for an application on a *path*, with Claude's
sign-in, and that our server then receives the usual signed Access header. TASK-04 tests that
before any code depends on it. If it fails, the fallback is an Access bypass for the MCP path
with a per-person API key as the only lock. That exposes one path to the internet, so it is
the owner's decision.

## 9. Order and size

| Stage | Tasks | Result |
| --- | --- | --- |
| 0 | 01 | Download your reading history in the app. No MCP |
| 1. Reads | 03, 06 | Claude Code at home can answer questions about the library |
| 1b. Outside | 04, 05 | The same from Claude on the web and phone, for other people too |
| 2. Mine and playlists | 02, 07, 08, 09 | Playlists, dynamic playlists, read marks, ratings |
| 3. Edits | 12, 10 | Per-person switches and setup page, then fix book info, with undo and a name in the history |
| 4. Imports | 11 | Add a waiting folder as a book |
| After each stage | 13 | Production check |

Each stage is usable alone. TASK-08 changes stored data (ratings move from the book to the
person), so it may need a rehearsal on a copy of production before it deploys; its file says
how to decide.

**Testing:** every tool has a permission test per role, a hidden-book case and a
two-user case. TASK-03 builds the shared harness. A real MCP client from the SDK runs against
the real router, not against the tool functions.

**Rollback:** the setting off makes the route answer 404. Nothing else depends on it.

## 10. Owner decisions, with what the plan assumes

| # | Question | Assumed |
| --- | --- | --- |
| D1 | May viewers (invited guests) make their own playlists through AI, as they can in the app today? | Yes |
| D2 | Edits and imports off for each person until they turn them on? | Yes |
| D3 | Whose are the ratings already stored on books? | The owner's |
| D4 | If path sign-in fails, open the MCP path to API keys only? | Ask again after TASK-04 |
