<!-- file: docs/agent-tasks/mcp-server/TASK-12-switches-and-setup.md -->
<!-- guid: 1fe8ebcf-23c6-4a9f-8854-7d9541ae9604 -->

# TASK-12: per-person switches, key presets and the setup page

**Model:** Sonnet (steps 1 and 2: Opus reviews) · **Effort:** M · **Topic:** `mcp-switches` · Start with [README.md](README.md).

## Build

1. **Switches:** one per tool group, stored per user. Defaults: Read, Mine and Playlists on;
   Edits and Imports off. `GET` and `PUT /api/v1/me/ai-access`. The PUT must be an interactive
   sign-in (register it with `credRoute`): neither an API key nor an MCP connection may widen its
   own reach. The generic preferences routes must refuse this key. An unreadable value means
   everything off except `whoami`.
2. The registry (TASK-03) offers a tool only when the permission **and** the switch allow it, for
   keys and Cloudflare sign-ins alike. `whoami` lists what is off and where to turn it on.
3. **Settings > Connect an AI:** the server's address, the switches in plain words (only the
   groups the person's role allows), and steps for Claude Code and for Claude on the web.
4. **Key presets** in the existing key dialog (`web/src/utils/apiKeyScopes.ts`): *AI, read only*
   (`library.view`), *AI, playlists* (`library.view`, `playlists.create`), *AI, editor* (adds
   `library.edit_metadata`, `scan.trigger`). Expiry preset 90 days. Only presets the person's
   role covers. Check what scopes a key really gets: keys made through the atom list also receive
   `books:reading`, which is why the switches exist.
5. The page shows the last 20 AI changes from the activity log for the person, with a link to
   each book.
6. Docs: `docs/mcp.md`, with example hostnames only.

> Built 2026-12-30, with two changes. The switches and setup steps are on the profile page, next to
> the API keys, not in Settings. Step 5 moved to TASK-10: the activity log is readable by everyone
> with `library.view`, so a person's own marks and playlists do not belong in it, and there are no
> shared edits to list until the edit tools exist.

## Tests

A key cannot change the switches; switch off then call is refused at once, with no restart; a
broken stored value fails closed; the preset's scopes match the tools `whoami` lists.
