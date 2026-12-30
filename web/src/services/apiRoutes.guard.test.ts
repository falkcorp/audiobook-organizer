// file: web/src/services/apiRoutes.guard.test.ts
// guid: 14210b99-2bf8-4ad8-a5f6-27c1262bc1eb

// Guard: every /api/v1 address api.ts calls is a route the server has, with that
// method. Two duplicate scans, "Unlink version" and the version read called routes
// that had been removed or never existed, and every click answered 404.
//
// The route list is the server's own table, which a Go test keeps equal to the
// real engine (internal/server/legacy_manifest_test.go).

import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';

const source = readFileSync(join(__dirname, 'api.ts'), 'utf8');
const manifest = readFileSync(
  join(__dirname, '../../../internal/server/legacy_manifest.go'),
  'utf8'
);

const routes = [...manifest.matchAll(/\{http\.Method(\w+), "\/api\/v1(\/[^"]+)"/g)].map((m) => ({
  method: m[1].toUpperCase(),
  segments: m[2].split('/'),
}));

function served(method: string, path: string): boolean {
  const want = path.split('/');
  return routes.some(
    (r) =>
      (method === '' || r.method === method) &&
      r.segments.length === want.length &&
      r.segments.every((s, i) => s === want[i] || s.startsWith(':') || want[i] === '*')
  );
}

/** Each literal address in api.ts, and the method of the call that uses it. */
function calls(): Array<{ line: number; method: string; path: string }> {
  const out: Array<{ line: number; method: string; path: string }> = [];
  for (const m of source.matchAll(/`\$\{API_BASE\}(\/[^`]*)`/g)) {
    const lineStart = source.lastIndexOf('\n', m.index) + 1;
    if (/^\s*(\/\/|\*)/.test(source.slice(lineStart, m.index))) continue;
    // `/x${qs}` and `/x?a=${b}`: what follows is a query string, not a segment.
    const path = m[1]
      .replace(/([^/])\$\{.*$/s, '$1')
      .replace(/\?.*$/s, '')
      .replace(/\$\{[^}]*\}/g, '*');
    const rest = source.slice(m.index, m.index + 1200).split('\n}')[0];
    // An address built away from its fetch, whose method is not a literal beside
    // it: any method will do.
    const direct =
      /apiFetch\(\s*$/.test(source.slice(0, m.index)) &&
      !/^`,\s*\w+\s*\)/.test(source.slice(m.index + m[0].length - 1));
    const method = rest.match(/method: '(\w+)'/)?.[1] ?? (direct ? 'GET' : '');
    out.push({ line: source.slice(0, m.index).split('\n').length, method, path });
  }
  return out;
}

describe('api.ts calls only routes the server has', () => {
  it('reads the route table and the calls', () => {
    expect(routes.length).toBeGreaterThan(300);
    expect(calls().length).toBeGreaterThan(200);
  });

  it('every address is served with its method', () => {
    const missing = calls()
      .filter((c) => !served(c.method, c.path))
      .map((c) => `${c.line}: ${c.method || 'any'} ${c.path}`);
    expect(missing).toEqual([]);
  });
});
