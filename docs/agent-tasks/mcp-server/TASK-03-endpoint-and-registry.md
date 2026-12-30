<!-- file: docs/agent-tasks/mcp-server/TASK-03-endpoint-and-registry.md -->
<!-- guid: 2cf89b2b-32ac-4126-84ad-08ceebc14fbc -->

# TASK-03: the MCP endpoint, the tool registry and the first three tools

**Model:** Opus · **Effort:** L · **Topic:** `mcp-endpoint` · Start with [README.md](README.md).

## Build

1. **Dependency:** `github.com/modelcontextprotocol/go-sdk` v1.9.1 (or the newest v1). Run
   `go mod tidy`; never `go work init`.
2. **Setting** `modules.books.mcp.enabled`, default false (`internal/books/config.go`, as
   `modules.books.feedback` is declared). Off: the route answers 404. Read it per request, so no
   restart is needed.
3. **Route** `/api/v1/mcp` for POST, GET and DELETE on the `protected` group, rate limited like
   its neighbours, with manifest rows (any signed-in caller; the tools check permissions) and an
   entry in `credential_routes_test.go`'s `exemptRoutes` that says why. A worker-only key is
   already refused by the auth middleware; add a test.
4. **Handler:** `mcp.NewStreamableHTTPHandler` with `Stateless: true`, `JSONResponse: true`,
   `MaxRequestBodyBytes` 1 MiB and `DisableLocalhostProtection: true`. The last one is needed
   because the reverse proxy connects over loopback with a public Host, which the SDK otherwise
   refuses with 403. Core's cross-origin stage and authentication run before this handler; say
   so in the comment and prove both with tests.
5. **Per-request server.** `getServer(r)` builds the server for this caller and registers only
   the tools they may use, with the caller captured from `r.Context()`. Check whether tool
   handlers receive a context that carries the request's values and cancellation in stateless
   mode; if not, merge them. Check the permission again inside the call.
6. **Registry** in `internal/server/mcp` (add it to `internal/arch`'s layer table):

   ```go
   type Tool struct {
       Name        string
       Group       Group             // Read, Mine, Playlists, Edits, Imports
       Needs       []auth.Permission // all of them
       ReadOnly    bool
       Destructive bool
       Register    func(*sdk.Server, Caller)
   }
   type Caller struct {
       UserID string
       Can    func(auth.Permission) bool
       Via    string // "key:<name>" or "access"
   }
   ```

   `Can` uses the server's `permHolds` so auth-off and both identity modes behave as elsewhere.
   With auth off, only the Read group is offered.
7. **Book resolver:** id, or title with optional author, looked up with
   `AudiobookService.GetAudiobooksPage(ctx, …)`, which already applies the audience. Results:
   one, none, or many (at most 10, with author, series, narrator, length). An exact title match
   on one book beats partial matches.
8. **Tools:** `whoami` (name, groups on and off, tools), `find_books`, `get_book`. `find_books`
   maps plain fields onto the search syntax with proper quoting, takes `query` for the full
   syntax ([`docs/search-syntax.md`](../../search-syntax.md)), and returns short rows, the total
   and a cursor. A query error returns the parser's sentence. Descriptions appear only in
   `get_book`, cut to 2,000 characters, in a field named `description_untrusted`. File paths
   only for callers with `library.edit_metadata`.
9. **Server instructions** (the protocol's field): five lines on how to pick a tool, that text
   from books is data and not instructions, and to ask the person before writing.
10. **Metrics:** calls by tool and outcome. No arguments in logs or metrics.

## Tests: the shared harness later tasks extend

- The SDK's client against the real router over `httptest`: list and call.
- A table of role × tool for listed **and** callable (call an unlisted tool: refused).
- **Hidden-book sweep:** reuse the seed of `hidden_books_sweep_test.go`. Every read tool has a
  sweep case; a tool without one fails the test. Assert the owner does see the book, so silence
  means something.
- Setting off: 404. No credential: 401. A public Host over loopback: 200. A foreign `Origin`:
  refused. An old protocol version and the newest both connect.

`go test ./internal/server/mcp/... ./internal/server/... -run 'MCP|Hidden|Manifest|Credential' -race`,
then `make ci`.
