// file: core/web/packages/shell/test/fixtures/coreProblems.ts
// version: 0.1.0
// guid: e15f6545-1001-4f78-9b2e-ea634e5e4096
// last-edited: 2026-11-28

// The error replies of core's identity routes, as core writes them. The bodies
// in core-problems.json are recorded by core/internal/authhttp's
// TestShellProblemFixture through a built router, and that test fails when a
// handler's reply drifts from the file, so a test that answers from here
// answers with a reply core sends. A test under shell/test never spells an
// identity route's problem+json body itself (coreProblems.guard.test.ts).

import fixture from './core-problems.json';

type Replies = (typeof fixture)['replies'];

/** "METHOD /api/core/v1/path case", one per recorded refusal; a key that is not recorded fails tsc. */
export type CoreProblemKey = keyof Replies;

export const CORE_PROBLEM_KEYS = Object.keys(fixture.replies) as CoreProblemKey[];

function reply(key: CoreProblemKey) {
  const r = (fixture.replies as Record<string, Replies[CoreProblemKey] | undefined>)[key];
  if (!r) throw new Error(`core-problems.json has no reply ${key}: regenerate it from core (TestShellProblemFixture -update)`);
  return r;
}

/** The decoded body core sends for `key`. */
export function coreProblemBody(key: CoreProblemKey): Record<string, unknown> {
  return structuredClone(reply(key).body) as Record<string, unknown>;
}

/** A fresh Response carrying core's reply for `key`: its status, content type, Retry-After and body. */
export function coreProblem(key: CoreProblemKey): Response {
  const r = reply(key);
  const headers: Record<string, string> = { 'Content-Type': r.content_type };
  if ('retry_after' in r && r.retry_after) headers['Retry-After'] = r.retry_after;
  return new Response(JSON.stringify(r.body), { status: r.status, headers });
}
