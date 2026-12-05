// file: core/web/packages/shell/test/shellRoutes.ts
// version: 0.1.0
// guid: 16cc5677-4b93-497f-b758-5a7dedf788a5
// last-edited: 2026-11-28

// The routes the shell's client calls, shared by the tests that pin them
// (clientOperations.equivalence.test.ts) and the tests that hold their error
// replies to what core sends (coreProblems.guard.test.ts). Not a test file, so
// importing it registers no tests twice.

export const API = '/api/core/v1';

// [method, path under /api/core/v1, public]: the routes the shell calls (07 §7.9.1).
// The last test below fails when shell/src calls a route this list does not name.
// POST /auth/bootstrap and GET /auth/providers are not here: nothing in shell/src
// calls either (bootstrap is a CLI/operator route; the shell's sign-in page lists
// no providers yet).
export const SHELL_ROUTES = [
  ['get', '/auth/status', true],
  ['get', '/me', false],
  ['post', '/auth/login', true],
  ['post', '/auth/logout', false],
  ['post', '/auth/setup', true],
  ['post', '/auth/invites/lookup', true],
  ['post', '/auth/invites/accept', true],
  ['post', '/auth/temp-login/consume', true],
  // UserMenu's default saves. The type checker pins their paths, methods and
  // PasswordChange's {current, new}; it does not pin PATCH /me's body: openapi-fetch
  // infers the request options generically, so the all-optional ProfilePatch gets
  // no excess-property check ({ mail } compiles). UserMenu.test.tsx pins {email}
  // at runtime for that reason.
  ['patch', '/me', false],
  ['put', '/me/password', false],
  ['get', '/settings/schema', false],
  ['get', '/settings', false],
  ['patch', '/settings', false],
] as const;

/**
 * The identity routes among them (core/internal/authhttp): every one but the
 * settings routes. Their error replies come from core's recorded fixture
 * (fixtures/core-problems.json), never from a body a test writes.
 */
export const IDENTITY_ROUTES = SHELL_ROUTES.filter(([, path]) => !path.startsWith('/settings'));
