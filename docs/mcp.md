<!-- file: docs/mcp.md -->
<!-- guid: 7d4cdd44-b1ac-4a33-8f76-72fd522a31cc -->

# Connecting an AI app

The server speaks the Model Context Protocol (MCP) at `/api/v1/mcp`. An AI app that connects
there can look up books, mark what you have read, look after your playlists, edit book details
and import new books, as you. It has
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
| Mark books for me | on | `mark_books`, `rate_books` |
| Change my playlists | on | `save_playlist`, `change_playlist_books` |
| Edit book details | off | `preview_book_edit`, `find_metadata`, `preview_metadata_match`, `apply_book_edit`, `book_history`, `undo_book_edit` |
| Import books | off | `list_importable`, `preview_import`, `import_book`, `job_status` |

A switch counts from the next thing the app tries. Only you, signed in on the web, can change
it: a key or an app cannot. `whoami` is always offered and says what is off and why.

Books the owner hid from you do not exist for the app either.

## Ratings

Everyone has their own stars and note for a book. `rate_books` changes only those of the person
the app acts for, and its answer holds the old ones, so the app can put them back. Rating a book
does not mark it read. Find books by your own stars with a query such as
`user_rating_overall:>=4`, which also works as the rule of a dynamic playlist.

## Editing books

These tools need the permission to edit book details as well as the switch.

- Nothing is saved in one step. An app first asks for a preview, which lists old and new values;
  `apply_book_edit` then saves exactly that. A preview works once, for ten minutes, for the person
  who asked for it, and not at all when the book changed in between.
- An edit does what the same edit in the web app does: it locks the fields against automatic
  updates and writes the tags of the audio files. A record found online leaves locked fields and
  the cover alone.
- The book's history names you and the app. `undo_book_edit` takes the newest change of a field
  back, or the last record taken over, unless someone changed the field since.
- Your profile page lists the last 20 edits AI apps made for you.

## Importing books

These tools need the permission to start scans and imports as well as the switch.

- `list_importable` shows the folders the server found and has not read in yet. The server takes
  them in by itself, in turn, so an app only needs to import one you want now.
- `preview_import` shows the one book a folder would become, and the books you have with the same
  title. The folder must directly hold the audio files of one book, inside a library or import
  folder. It changes nothing.
- `import_book` makes that book, unless the files changed since the preview. Damaged files are
  found only at this point; the folder is then refused and nothing is made. Calling it again with
  the same preview never makes a second book.
- Moving the files into the library folder follows the server's own setting. Asking for it by name
  needs the permission to organize.
- A large book takes minutes. The app gets the answer "importing" after 45 seconds and asks
  `job_status`; the import goes on when the app leaves. A person has one import running at a time.

An app cannot start a scan or import a whole folder tree.

## Claude Code

1. On your profile page, under "What AI apps may do for me", choose what the app may do and press
   "Make the command". It makes an API key that works for a year and shows one command with the key
   in it. The key is shown only once.
2. Run the command. It looks like this, and works in every folder:

```bash
claude mcp add --scope user --transport http audiobooks https://books.example.com/api/v1/mcp \
  --header "Authorization: Bearer YOUR_KEY"
```

3. Ask it "who am I in my audiobook library?".

To change to another key, first run `claude mcp remove --scope user audiobooks`.

An AI app's key starts with `mcp_`, so an admin can tell these keys apart and refuse them all with one
switch (Settings, API Keys, All Keys).

You can also make the key yourself in the API key dialog: "AI, read only", "AI, playlists" and
"AI, editor" fill in the scopes. A key can only have scopes your role has. With "AI, read only"
(`library.view` and nothing else) the app is offered no tool that changes anything, so it cannot
mark books either; "AI, playlists" can.

If the server sits behind a sign-in page such as Cloudflare Access, use the address that does
not go through it: an API key does not pass that page. The profile page says so when you open it
through Cloudflare Access, and makes no key there.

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
