// file: core/web/packages/shell/test/coreProblems.guard.test.ts
// version: 0.1.0
// guid: ed1a0ff8-ae82-4b73-8e6e-c23a32573110
// last-edited: 2026-11-28

// Holds the shell's tests to the replies core sends. A test that stubs an
// identity route's refusal answers with fixtures/coreProblems.ts, whose bodies
// core's own test records and keeps current; it never writes a problem+json
// body itself. Hand-written bodies are how a test once passed on a `detail` core
// never sends (core's 422s carry the message in errors[0]).
//
// The rule is file-level, so a local helper cannot hide a body from it: a test
// file that spells `application/problem+json` must be on INLINE_OK, with the
// reason it may, and must not name an identity route.

import { readdirSync, readFileSync } from 'node:fs';
import { join, relative, resolve } from 'node:path';
import { describe, expect, it } from 'vitest';
import { CORE_PROBLEM_KEYS, coreProblem } from './fixtures/coreProblems';
import { API, IDENTITY_ROUTES, SHELL_ROUTES } from './shellRoutes';

const TEST = resolve(__dirname);

/** Test files that build a problem+json body inline, and why each may. */
const INLINE_OK: Record<string, string> = {
  'schemaForm.test.tsx': 'stubs the settings routes only (confighttp, not identity): their 409 locked_by and 403 need members',
  'buildId.test.ts': "tests api-client's typed error on the modules route (/api/core/v1/modules), which is no identity route",
};

/** Files that are the fixture's own machinery. */
const SELF = new Set(['fixtures/coreProblems.ts', 'coreProblems.guard.test.ts']);

function files(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((d) => {
    const p = join(dir, d.name);
    if (d.isDirectory()) return files(p);
    return /\.tsx?$/.test(d.name) ? [p] : [];
  });
}

const escape = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');

/** The identity paths a file names, as a whole path segment ('/me' does not match inside '/me/password'). */
function identityPathsIn(text: string): string[] {
  const paths = [...new Set(IDENTITY_ROUTES.map(([, p]) => p))];
  return paths.filter((p) => new RegExp(`(?<![\\w/-])(${escape(API)})?${escape(p)}(?![\\w/-])`).test(text));
}

/** What the rule says about one file; empty when it passes. */
export function violations(rel: string, text: string): string[] {
  if (SELF.has(rel) || !/application\/problem\+json/i.test(text)) return [];
  const out: string[] = [];
  if (!(rel in INLINE_OK)) out.push(`${rel} builds a problem+json body inline; answer from fixtures/coreProblems.ts`);
  const named = identityPathsIn(text);
  if (named.length > 0) out.push(`${rel} builds a problem+json body inline and names identity route(s) ${named.join(', ')}`);
  return out;
}

describe("the shell's tests answer identity refusals with core's recorded replies", () => {
  const all = files(TEST).map((f) => ({ rel: relative(TEST, f), text: readFileSync(f, 'utf8') }));

  it('scans the test tree (not vacuous)', () => {
    expect(all.some((f) => f.rel === 'layout/UserMenu.test.tsx')).toBe(true);
    expect(all.some((f) => f.rel === 'auth.flow.test.tsx')).toBe(true);
  });

  it('no test file writes an identity refusal by hand', () => {
    expect(all.flatMap((f) => violations(f.rel, f.text))).toEqual([]);
  });

  it('every INLINE_OK entry still exists and still needs the exception', () => {
    for (const rel of Object.keys(INLINE_OK)) {
      const f = all.find((x) => x.rel === rel);
      expect(f, rel).toBeDefined();
      expect(/application\/problem\+json/i.test(f?.text ?? ''), rel).toBe(true);
    }
  });

  it('flags an inline identity stub, through a helper too', () => {
    const helper = `
      function problem(status: number) {
        return new Response('{}', { status, headers: { 'Content-Type': 'application/problem+json' } });
      }
      const routes = { 'PUT /me/password': () => problem(422) };`;
    expect(violations('layout/UserMenu.test.tsx', helper)).toHaveLength(2);
    expect(violations('schemaForm.test.tsx', helper)).toEqual([
      'schemaForm.test.tsx builds a problem+json body inline and names identity route(s) /me/password',
    ]);
    expect(violations('layout/UserMenu.test.tsx', "coreProblem('PUT /api/core/v1/me/password wrong-current')")).toEqual([]);
  });
});

describe('core-problems.json', () => {
  const routeOf = (key: string) => {
    const [method, path] = key.split(' ');
    return `${method.toLowerCase()} ${path}`;
  };

  it('records at least one refusal for every identity route the shell calls', () => {
    const recorded = new Set(CORE_PROBLEM_KEYS.map(routeOf));
    const missing = IDENTITY_ROUTES.filter(([m, p]) => !recorded.has(`${m} ${API}${p}`)).map(([m, p]) => `${m} ${p}`);
    expect(missing).toEqual([]);
  });

  it('records no route the shell does not call', () => {
    const listed = new Set(SHELL_ROUTES.map(([m, p]) => `${m} ${API}${p}`));
    expect(CORE_PROBLEM_KEYS.map(routeOf).filter((r) => !listed.has(r))).toEqual([]);
  });

  it('answers as a problem+json Response with the recorded status', async () => {
    for (const key of CORE_PROBLEM_KEYS) {
      const res = coreProblem(key);
      expect(res.headers.get('Content-Type'), key).toBe('application/problem+json');
      expect(res.status, key).toBeGreaterThanOrEqual(400);
      const body = (await res.json()) as { status: number; code: string };
      expect(body.status, key).toBe(res.status);
      expect(body.code, key).toBeTruthy();
    }
  });
});
