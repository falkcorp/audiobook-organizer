// file: core/web/packages/shell/test/clientOperations.equivalence.test.ts
// version: 0.1.0
// guid: b5c8f8a7-9250-4584-8cad-34ecc7d38903
// last-edited: 2026-11-22

// What the shell's client must keep doing when its hand-typed operation table
// (api/interim.ts, now deleted) is replaced by the generated one: every route the shell calls
// is in core.json at the same method and path, with the same `public` flag, and
// a client reads that flag the same way. The expected rows are written out by
// hand (shellRoutes.ts), not imported from the generated table, so the test
// outlives the table it was copied from; the last block checks the rows against
// the calls shell/src actually makes.

import { readdirSync, readFileSync } from 'node:fs';
import { join, relative, resolve } from 'node:path';
import { coreOperations } from '@mediacore/api-client';
import { describe, expect, it } from 'vitest';
import { createShellClient } from '../src/api/client';
import { API, SHELL_ROUTES } from './shellRoutes';

describe('the shell routes in the generated operation table', () => {
  it.each(SHELL_ROUTES)('%s %s is in core.json with public=%s', (method, path, isPublic) => {
    const found = coreOperations.filter((o) => o.method === method && o.path === `${API}${path}`);
    expect(found).toHaveLength(1);
    expect(found[0]?.public).toBe(isPublic);
  });

  it.each(SHELL_ROUTES)('a shell client treats %s %s as public=%s', (method, path, isPublic) => {
    const client = createShellClient({ buildId: 'test', shell: true, baseUrl: 'http://192.0.2.1' });
    expect(client.runtime.skipAuthRedirect(method, `${API}${path}`)).toBe(isPublic);
  });
});

// Every typed client call in shell/src: `.GET(`, `.POST(`, `.PUT(`, `.PATCH(` or
// `.DELETE(` followed (across whitespace and newlines) by its first argument.
const SRC = resolve(__dirname, '../src');
const CALL = /\.(GET|POST|PUT|PATCH|DELETE)\(\s*([^,)\s]+)/g;

function sourceFiles(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((d) => {
    const p = join(dir, d.name);
    if (d.isDirectory()) return sourceFiles(p);
    return /\.tsx?$/.test(d.name) ? [p] : [];
  });
}

describe('every typed call in shell/src is a pinned route', () => {
  const calls = sourceFiles(SRC).flatMap((file) =>
    [...readFileSync(file, 'utf8').matchAll(CALL)].map((m) => ({ file: relative(SRC, file), method: m[1].toLowerCase(), arg: m[2] })),
  );

  it('finds the calls it checks (the scan is not vacuous)', () => {
    expect(calls.length).toBeGreaterThanOrEqual(SHELL_ROUTES.length);
  });

  it('names each path as a string literal under /api/core/v1, listed in SHELL_ROUTES', () => {
    const listed = new Set(SHELL_ROUTES.map(([m, p]) => `${m} ${API}${p}`));
    const unlisted = calls
      .filter((c) => {
        const lit = /^(['"`])([^'"`$]+)\1$/.exec(c.arg);
        return !lit || !listed.has(`${c.method} ${lit[2]}`);
      })
      .map((c) => `${c.file}: ${c.method.toUpperCase()} ${c.arg}`);
    expect(unlisted).toEqual([]);
  });

  it('lists no route that shell/src does not call', () => {
    const called = new Set(calls.map((c) => `${c.method} ${c.arg.slice(1, -1)}`));
    const uncalled = SHELL_ROUTES.filter(([m, p]) => !called.has(`${m} ${API}${p}`)).map(([m, p]) => `${m} ${p}`);
    expect(uncalled).toEqual([]);
  });
});
