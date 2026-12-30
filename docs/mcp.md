<!-- file: docs/mcp.md -->
<!-- guid: 7d4cdd44-b1ac-4a33-8f76-72fd522a31cc -->

# Connecting an AI app

The server speaks the Model Context Protocol (MCP) at `/api/v1/mcp`. An AI app that connects
there can look up books, mark what you have read and look after your playlists, as you. It has
no tool that deletes or merges books, changes a setting, an account or a key.

Design and reasons: [plans/2026-12-29-mcp-server.md](plans/2026-12-29-mcp-server.md).

## Turn it on

It is off until an administrator sets `modules.books.mcp.enabled`; until then the address
answers 404. It takes effect at once:

```bash
curl -X PATCH https://books.example.com/api/core/v1/settings \
  -H "Authorization: Bearer $ADMIN_SESSION" -H 'Content-Type: application/json' \
  -d '{"set": {"modules.books.mcp.enabled": true}}'
```

## What an app may do

A tool is offered only when all three allow it:

1. **Your role.** An app never gets more than you have.
2. **The key**, when the app signs in with one: only the scopes it was made with.
3. **Your switches**, on your profile page under "What AI apps may do for me":

| Switch | Starts | Tools |
| --- | --- | --- |
| Look things up | on | `find_books`, `get_book`, `browse`, `my_reading`, `list_playlists`, `get_playlist` |
| Mark books for me | on | `mark_books` |
| Change my playlists | on | `save_playlist`, `change_playlist_books` |
| Edit book details | off | none yet |
| Import books | off | none yet |

A switch counts from the next thing the app tries. Only you, signed in on the web, can change
it: a key or an app cannot. `whoami` is always offered and says what is off and why.

Books the owner hid from you do not exist for the app either.

## Claude Code

1. On your profile page, create an API key. "AI, read only", "AI, playlists" and "AI, editor"
   fill in the scopes. A key can only have scopes your role has.
2. Run this with your key:

```bash
claude mcp add --transport http audiobooks https://books.example.com/api/v1/mcp \
  --header "Authorization: Bearer YOUR_KEY"
```

3. Ask it "who am I in my audiobook library?".

If the server sits behind a sign-in page such as Cloudflare Access, use the address that does
not go through it: an API key does not pass that page.

## Claude on the web and phone

These connect from Anthropic's servers and cannot send a key, so they need the outside sign-in
that is not built yet (plan, section 8).

## When something is refused

| Answer | Meaning |
| --- | --- |
| 404 | The endpoint is switched off |
| 401 | No key, or one that expired or was revoked |
| 403 | A fingerprint-worker key: those open nothing else |
| A tool is missing | Ask the app to run `whoami`; it lists each missing tool with the reason |
