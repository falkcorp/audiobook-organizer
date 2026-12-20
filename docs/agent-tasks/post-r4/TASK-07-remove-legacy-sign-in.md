<!-- file: docs/agent-tasks/post-r4/TASK-07-remove-legacy-sign-in.md -->
<!-- guid: 77e860db-e4f9-4b38-bb1d-316a95bbe63c -->

# TASK-07: remove the legacy sign-in code left after the identity flip

**Model:** Opus · **Priority:** P2 · **Effort:** L (two or three PRs)
**Topic:** `remove-legacy-sign-in`
**TODO ids:** `F4-08-LEGACY-AUTH-ROUTES`, `LEGACY-SELF-ROUTES-IDENTITY`, `DEAD-LEGACY-AUTH-GATES`,
`ACCESS-ONE-VERIFIER`, `F4-08-FIXER-TARGET-ACCOUNT`, `F4-08-OWNER-CHOICE-NOT-SYSTEM`

Start with the shared start block in [../finish-2026-12/README.md](../finish-2026-12/README.md),
then read [../HANDOFF.md](../HANDOFF.md) sections 1 to 5.

**Why P2, not P3:** this is dead code on the sign-in path of a public repository. Dead
auth routes and a second Cloudflare Access verifier are attack surface and make every
security review harder. The R3 upgrade floor means no store can boot on the pre-flip
(HEAD identity) path any more, so the reason these were kept is gone.

## Problem

The F4-08 identity flip (live since 2026-12-02) moved sign-in, sessions, keys and accounts
onto core (`/api/core/v1/auth/...`, `core/auth`). The R3 floor (v0.233.0) refuses every
pre-flip store. Left behind (main 4cfeb20, 2026-12-20):

- `internal/legacyoauth` (~1,350 lines). Its package comment says "F4-08 deletes it with
  the routes that call it". Production users: `internal/cfaccess/{verifier,late_verifier,binder}.go`,
  `internal/server/{wire_oauth,invite_guest_access,wire_abs_routes,login_gate}.go`,
  `internal/server/handlers/oauth_login.go`, `internal/server/middleware/{absauth,absauth_identity}.go`,
  `internal/books/identity_policy.go`. Most only use `IdentityClaims`, `Config` or
  `ParseAllowedEmails`; `wire_oauth.go` and `handlers/oauth_login.go` still build HEAD's
  GitHub/Google OAuth flow.
- `internal/server/legacyauth`, an adapter from core's principal to HEAD's permission atoms
  and user record, imported by ~40 files (`credential_routes.go`, `gone.go`,
  `audience_middleware.go`, `guest_key_users.go`, `maintenance_dispatcher.go`,
  `middleware/absauth.go` and others).
- HEAD's account routes and self-service routes still mounted on gin, each answering
  401/404/500 because they read books' user/session/role rows that the M3 cutover emptied
  (TODO `F4-08-LEGACY-AUTH-ROUTES`, `LEGACY-SELF-ROUTES-IDENTITY`).
- `internal/server/{invite_gate,login_gate,bootstrap_gate}.go` (TODO `DEAD-LEGACY-AUTH-GATES`).
- Two Cloudflare Access verifiers and two allow-lists (TODO `ACCESS-ONE-VERIFIER`).
- Two fixers and two owner-picking heuristics that still read books' retired user records
  (TODO `F4-08-FIXER-TARGET-ACCOUNT`, `F4-08-OWNER-CHOICE-NOT-SYSTEM`).

Read each TODO item in full in `TODO.md` before starting: they carry details and decisions.

## The one hard constraint

The **Audiobookshelf-compatible API** (unprefixed root routes, `wire_abs_routes.go`,
`middleware/absauth*.go`) is the only frozen external contract. Phone apps sign in
through it. Anything ABS sign-in still needs from `legacyoauth` or `legacyauth` moves to
a books package or onto core; it is not deleted. ABS login, token refresh and OIDC must
behave the same before and after. Pin that with tests first.

## Steps

1. **Map it with the compiler.** Delete `internal/legacyoauth` and `internal/server/legacyauth`
   in a scratch branch and read every build error. Sort each use into: dead (pre-flip
   path only), ABS (must keep working), Cloudflare Access, shared type (`IdentityClaims`,
   allow-list parsing), HEAD OAuth login. Put the table in the PR. Verify any comment that
   says something must stay.
2. **Review the plan adversarially** (owner's standing rule): look for a route, a cookie or
   a key type (`abk_` imported vs core-native `mck_`) that would silently stop working.
   List what you changed and why.
3. **PR A: delete dead routes and gates.** HEAD account/self-service routes either deleted or
   answering 410 through `gone()` naming core's route (pick one per route, say why).
   Delete the three gates. Re-pin the route-table goldens, the legacy manifest counts, the
   basic-gate/public-route goldens and `credential_routes_test.go`.
4. **PR B: one Access verifier.** Do `ACCESS-ONE-VERIFIER` as its TODO describes, including
   the `mck_` key check in `KeyPresented`.
5. **PR C: delete `legacyoauth` and `legacyauth`.** Move the surviving pieces (shared claim
   type, allow-list parsing, whatever ABS needs) to their right home, rewire callers to
   core's principal and permission checker, fix the two fixers and the owner heuristics.
   Decide with evidence whether HEAD's GitHub/Google OAuth login (`wire_oauth.go`) still
   has any caller now that core owns OIDC (`core/auth/oidc`); if core covers it, delete it.

## Tests

- Before any change: tests that ABS login, ABS token use, Cloudflare Access sign-in and a
  service-token request work on the identity build. They must pass unchanged after each PR.
- `go test ./internal/server/... ./internal/cfaccess/... ./internal/books/... -race`
- `make lint-deadcode-ratchet`, `go test ./internal/arch/...`, `make mocks-check`
- `make test-e2e` auth-flow spec (`web/tests/e2e/auth-flow.spec.ts`).

## Do not

- Change core's auth (`core/auth`) behaviour beyond what a moved piece needs.
- Change any ABS route's path, status codes or JSON shape.

## Done when

The two packages and the dead routes/gates are gone, ABS and Access sign-in tests pass,
the six TODO items are ticked in `TODO.md`, each PR has a headerless `changelog.d/`
fragment, and this row is checked off in `HANDOFF.md`.
