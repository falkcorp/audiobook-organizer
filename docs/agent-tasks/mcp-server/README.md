<!-- file: docs/agent-tasks/mcp-server/README.md -->
<!-- guid: 50fafe79-c0f3-4cb0-9e62-b138445b755c -->

# MCP server: task index

Owner's ask (2026-12-29): an endpoint AI sessions and other people can connect to that does
"a lot of what a user can do through the api without all the hassle of knowing all the APIs",
with the same permissions as everything else.

**Read the design first:** [`docs/plans/2026-12-29-mcp-server.md`](../../plans/2026-12-29-mcp-server.md)
(§4 the holes, §6 who may do what, §7 the tools). Then [`../HANDOFF.md`](../HANDOFF.md)
sections 1 to 5. **Don't start a task until its HANDOFF row says it is cleared to build.**

## Rules for every task here

- **A tool calls the same function the web handler calls.** Never the store directly, never an
  HTTP request to our own routes. If the logic sits inside a gin handler, move it out first and
  let both call it.
- **Identity comes from the request, never from an argument.** No tool takes a user.
- **Every book goes through the caller's visible library** before anything is returned or
  written. A hidden book answers exactly like one that does not exist.
- **Books are named by id or by title.** Use the shared resolver (TASK-03). A write tool with
  more than one match writes nothing and returns the choices.
- **Every tool declares** its group, its permission, its read-only and destructive hints, and a
  hidden-book sweep case. A test fails without them.
- **Errors are sentences** the AI can act on ("3 books match 'Dune': …"), returned as a tool
  error. Internal error text is logged, never returned.
- **No delete, merge, trash, bulk-job, settings, user or key tool.** Adding one is an owner
  decision.
- This repo is public: `books.example.com`, no real hosts, ids, people or library titles.

## Shared start block

```bash
REPO=/path/to/audiobook-organizer
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/<topic>" -b agent/<topic> origin/main
cd "$REPO/.worktrees/<topic>"
```

Line numbers drift: find each named function with `grep -n`. Local Go runs may need
`GOGC=50` and `-p 2` to stay inside memory.

## Tasks

| # | Task | Model | Depends on |
| --- | --- | --- | --- |
| 01 | [Download your reading history](TASK-01-reading-history-export.md) | Sonnet | none |
| 02 | [Playlist routes check `playlists.create`](TASK-02-playlist-permission.md) | Opus | none |
| 03 | [MCP endpoint, tool registry, first three tools](TASK-03-endpoint-and-registry.md) | Opus | none |
| 04 | [Test the Cloudflare sign-in on a path](TASK-04-access-spike.md) | Claude | none |
| 05 | [Accept the MCP path's own Access application](TASK-05-access-path-audience.md) | Opus | 03, 04 |
| 06 | [The other read tools](TASK-06-read-tools.md) | Sonnet | 01, 03 |
| 07 | [Mark books read or unread](TASK-07-mark-books.md) | Sonnet | 03 |
| 08 | [Ratings per person, and the rating tool](TASK-08-per-user-ratings.md) | Opus | 03 for the tool |
| 09 | [Playlist tools](TASK-09-playlist-tools.md) | Sonnet | 02, 06 |
| 10 | [Edit history says who, and the book edit tools](TASK-10-book-edits.md) | Opus | 03, 12 |
| 11 | [Import tools](TASK-11-imports.md) | Opus | 10 (preview ids) |
| 12 | [Per-person switches, key presets, setup page](TASK-12-switches-and-setup.md) | Sonnet | 03 |
| 13 | [Production check](TASK-13-prod-check.md) | Claude | each stage's deploy |

01, 02, 03 and 04 share no files and can run side by side.
