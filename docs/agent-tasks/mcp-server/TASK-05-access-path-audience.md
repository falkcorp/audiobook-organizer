<!-- file: docs/agent-tasks/mcp-server/TASK-05-access-path-audience.md -->
<!-- guid: cbead62b-0632-439f-b259-b5ad483be2d4 -->

# TASK-05: accept the MCP path's own Access application

**Model:** Opus · **Effort:** M · **Topic:** `mcp-access-audience` · Needs TASK-04's answers. Start with [README.md](README.md).

## What exists

`internal/cfaccess`: `NewCFAccessVerifier(ctx, teamDomain, aud)` checks one audience; the
extension runs in core's sign-in stage at order 150, after API keys. A header that does not
verify is a hard 401, so an assertion for a second application is refused today.

## Build

1. Owner-protected setting `modules.books.mcp.access_aud` (same `protect:"owner"` treatment as
   `cf_access_aud`). Empty: nothing changes.
2. The audience follows the **path**, both ways:
   - on `/api/v1/mcp`, accept the MCP audience, and the main one too, so a browser session keeps
     working;
   - on every other path, accept the main one only. An MCP token on any other route is a 401.
   Compare the cleaned path the router will match. Test `//api/v1/mcp`, `/api/v1/mcp/../me` and
   encoded slashes.
3. An assertion with the MCP audience never sets `Assertion.Owner`: an AI's connection is not
   the owner's own verified sign-in. No tool needs it; this keeps it so.
4. Share the key cache between the two verifiers (one fetch, same issuer).
5. The other readers of the assertion (`clientaddr.go`, the ABS resolver, the service-token
   bouncer) keep the main audience only. List them in the PR.

## Tests

The matrix {main, MCP, other, expired} × {MCP path, API path, ABS path, `/`}, the owner flag, and
an unknown person. Extend `internal/cfaccess/extension_test.go` and add a boot test like
`internal/books/identity_access_boot_test.go`.
