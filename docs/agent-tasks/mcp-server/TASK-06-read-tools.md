<!-- file: docs/agent-tasks/mcp-server/TASK-06-read-tools.md -->
<!-- guid: b7ac73eb-29dd-440c-9697-088fb4f3f83e -->

# TASK-06: the other read tools

**Model:** Sonnet · **Effort:** M · **Topic:** `mcp-read-tools` · Start with [README.md](README.md). Extends TASK-03's registry and harness.

| Tool | Calls | Notes |
| --- | --- | --- |
| `my_reading` | `ReadingHistory` (TASK-01) | Status, from, to, include elsewhere. Permission `library.view`. Always says how many have no finish date, so the AI does not present an incomplete list as complete |
| `browse` | The list services behind `/authors`, `/series`, `/narrators`, `/tags` | `kind`, `contains`, `unfinished_only` for series. Hidden names stay hidden (`HiddenCreditsFrom`) |
| `list_playlists` | `ListUserPlaylistsForUser` | The caller's only |
| `get_playlist` | The logic of `PlaylistHandler.GetPlaylist` | Move it out of the handler first. By name or id. Hidden books are left out and counted as "not available to you" |

A narrower query beats paging: when a list is cut, the answer says the total and names the
filters that would shorten it.

## Tests

Role table, hidden-book sweep case and two-user case for each tool; `my_reading` equals the
export route for the same data; a dynamic playlist while the search index is still loading
answers "try again shortly", not an empty list.
