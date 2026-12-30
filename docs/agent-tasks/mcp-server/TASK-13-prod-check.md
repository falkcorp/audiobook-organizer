<!-- file: docs/agent-tasks/mcp-server/TASK-13-prod-check.md -->
<!-- guid: 6048a4f3-0979-48a8-ac5f-9dae8ba10702 -->

# TASK-13: production check

**Model:** Claude (needs production) · **Effort:** S per stage · Not for an outside AI.

After each stage deploys, with the setting on:

1. **Reads:** Claude Code at home connects with a read-only key. "List every book I have read"
   matches the export's row count. Note response size and time for the largest answers; the target
   is under 2 seconds and under 25,000 tokens.
2. **Outside:** create the path's Access application as TASK-04 found, set
   `modules.books.mcp.access_aud`, connect Claude on the web and the phone. An MCP token on
   another API route must be refused.
3. **A second person** connects as themselves: their own playlists and reading only, and a hidden
   book cannot be found by any tool.
4. **Mine and playlists:** make a dynamic playlist and open it in an Audiobookshelf app. Mark one
   book read with an old date, rate it, put both back. Run the rating copy job's preview and show
   the owner the count before applying.
5. **Edits:** one edit, its file tags, its history name, its undo. Take a snapshot first.
6. **Imports:** one waiting folder the owner has picked.

Record results here with no hosts, ids, people or titles, and put specifics in the private infra
repo.
