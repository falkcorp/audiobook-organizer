// file: web/src/lib/pagePaths.guard.test.ts
// guid: 296f5da2-9b39-432b-bd62-59e3bf716474

// Fails when app code spells a page path out instead of taking it from
// lib/pagePaths.ts, so moving the audiobook pages under /books/ (F9-03) stays a
// one-file change. Test files, the API services, the mobile app (its own base in
// mobile/paths.ts) and comments are not checked.

import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join, relative } from 'node:path';
import { describe, expect, it } from 'vitest';
import { BOOKS_BASE, bookPath, pagePaths, withQuery } from './pagePaths';

const SRC = join(__dirname, '..');
const SKIP = ['lib/pagePaths.ts', 'mobile/', 'services/', 'test/'];
const PAGE_SEGMENTS = [
  'dashboard',
  'login',
  'setup',
  'settings',
  'system',
  'diagnostics',
  'activity',
  'operations',
  'users',
  'invite',
  'library',
  'fingerprints',
  'works',
  'files',
  'series',
  'authors',
  'playlists',
  'collections',
  'versions',
  'review',
  'profile',
  'dedup',
];
// A quoted or template string that starts with /<page segment> and then ends, or
// goes on with ?, # or /.
const RAW_PAGE = new RegExp(`(['"\`])/(?:${PAGE_SEGMENTS.join('|')})(?=[?#/'"\`])`);

function sourceFiles(dir: string): string[] {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name);
    if (statSync(path).isDirectory()) return name === '__tests__' ? [] : sourceFiles(path);
    return /\.(ts|tsx)$/.test(name) && !/\.test\.tsx?$/.test(name) ? [path] : [];
  });
}

/** Lines of `source` with a raw page path, comment lines and API routes left out. */
function rawPagePathLines(source: string): string[] {
  // Block comments (JSX ones included) are blanked first, keeping line breaks.
  return source
    .replace(/\/\*[\s\S]*?\*\//g, (c) => c.replace(/[^\n]/g, ' '))
    .split('\n')
    .filter((line) => {
      const t = line.trim();
      if (t.startsWith('//') || t.startsWith('*') || t.startsWith('/*') || t.startsWith('{/*'))
        return false;
      return RAW_PAGE.test(line.replace(/\/api\/[^'"`]*/g, ''));
    })
    .map((line) => line.trim());
}

describe('page paths come from lib/pagePaths', () => {
  it('no app file spells a page path out', () => {
    const offenders = sourceFiles(SRC).flatMap((file) => {
      const rel = relative(SRC, file).split('\\').join('/');
      if (SKIP.some((s) => rel === s || rel.startsWith(s))) return [];
      return rawPagePathLines(readFileSync(file, 'utf8')).map((line) => `${rel}: ${line}`);
    });
    expect(offenders).toEqual([]);
  });

  it('the guard catches the forms it is meant to', () => {
    expect(rawPagePathLines("navigate('/library');")).toHaveLength(1);
    expect(rawPagePathLines('<Link to={`/library/${id}`} />')).toHaveLength(1);
    expect(rawPagePathLines('<Button to="/settings" />')).toHaveLength(1);
    expect(rawPagePathLines("fetch('/api/v1/library/x')")).toHaveLength(0);
    expect(rawPagePathLines("// navigate('/library')")).toHaveLength(0);
    expect(rawPagePathLines('{/*\n  the `<a href="/dedup/x">` it replaced\n*/}')).toHaveLength(0);
    expect(rawPagePathLines("const p = '/librarian';")).toHaveLength(0);
  });

  it('keeps every page at its shell-era address', () => {
    // F9-03 moved the audiobook pages under /books; the shell-classified pages
    // (dashboard, settings, system, activity) stay unprefixed.
    expect(BOOKS_BASE).toBe('/books');
    expect(pagePaths.library).toBe('/books/library');
    expect(pagePaths.review).toBe('/books/review');
    expect(pagePaths.dashboard).toBe('/');
    expect(pagePaths.settings).toBe('/settings');
    expect(pagePaths.system).toBe('/system');
    expect(pagePaths.operations).toBe('/activity');
    expect(bookPath('a b', 'tab=files')).toBe('/books/library/a%20b?tab=files');
    expect(withQuery(pagePaths.library)).toBe('/books/library');
  });
});
