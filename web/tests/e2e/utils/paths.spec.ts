// file: web/tests/e2e/utils/paths.spec.ts
// guid: e2e97a2a-7fe7-4997-84cd-91b2144fbc3d

// Three checks on ./paths, none of which opens a browser.
//
// 1. Every helper returns the shell-era address (F9-03, spec 07 section 7.11):
//    the literals below are spelled out on purpose, so this file is exempt from
//    the guard. Before F9-03 they were the pre-shell addresses the specs used.
// 2. Each page path is the app's own (src/lib/pagePaths.ts), so the specs and
//    the SPA cannot drift apart.
// 3. No spec spells out a page path in goto, toHaveURL, waitForURL or
//    expectFinalUrl, so a page move is a change to paths.ts only. The guard's
//    own samples show what it catches and allows.

import { readdirSync, readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { expect, test } from '@playwright/test';
import { BOOKS_BASE as APP_BOOKS_BASE, pagePaths, settingsPanelPath } from '../../../src/lib/pagePaths';
import { findRawPagePaths } from './pathLiteralGuard';
import {
  BOOKS_BASE,
  bookPath,
  collectionPath,
  dedupPath,
  inviteLinkPath,
  legacyInviteLinkPath,
  legacyTempLoginLinkPath,
  libraryPath,
  paths,
  reviewLanePath,
  reviewPath,
  settingsPath,
  tempLoginLinkPath,
  urlContains,
  urlContainsAny,
  urlEndsWith,
  urlGlob,
  urlReaches,
} from './paths';

const E2E_DIR = join(dirname(fileURLToPath(import.meta.url)), '..');

test.describe('paths: the shell-era addresses (F9-03)', () => {
  test('page paths', () => {
    expect(BOOKS_BASE).toBe('/books');
    expect(paths.home).toBe('/');
    expect(paths.dashboard).toBe('/');
    expect(paths.login).toBe('/login');
    expect(paths.setup).toBe('/setup');
    expect(paths.library).toBe('/books/library');
    expect(paths.settings).toBe('/settings');
    expect(paths.diagnostics).toBe('/system');
    expect(paths.collections).toBe('/books/collections');
    expect(paths.series).toBe('/books/series');
    expect(paths.authors).toBe('/books/authors');
    expect(paths.operations).toBe('/activity');
    expect(paths.activity).toBe('/activity');
    expect(paths.review).toBe('/books/review');
    expect(paths.files).toBe('/books/files');
    expect(paths.dedup).toBe('/dedup');
    expect(paths.dedupLabels).toBe('/dedup/labels');
    expect(paths.authorsDedup).toBe('/authors/dedup');
    expect(paths.booksDedup).toBe('/books/dedup');
    expect(paths.invite).toBe('/invite');
    expect(paths.tempLogin).toBe('/login/temp');
    expect(paths.legacyTempLogin).toBe('/auth/temp-login');
  });

  test('one-time-token link pages', () => {
    expect(inviteLinkPath('t0')).toBe('/invite#token=t0');
    expect(legacyInviteLinkPath('t0')).toBe('/invite/t0');
    expect(tempLoginLinkPath('t0')).toBe('/login/temp#token=t0');
    expect(legacyTempLoginLinkPath('t0')).toBe('/auth/temp-login?token=t0');
  });

  test('library list and book detail', () => {
    expect(libraryPath()).toBe('/books/library');
    expect(libraryPath('sort=title&order=asc')).toBe('/books/library?sort=title&order=asc');
    expect(libraryPath('search=read_status:finished')).toBe('/books/library?search=read_status:finished');
    expect(libraryPath(`limit=${1000}`)).toBe('/books/library?limit=1000');
    expect(libraryPath(`search=${encodeURIComponent('tag:"Robin"')}`)).toBe(
      `/books/library?search=${encodeURIComponent('tag:"Robin"')}`,
    );
    expect(bookPath('book-1')).toBe('/books/library/book-1');
    expect(bookPath('01ABC', 'tab=files')).toBe('/books/library/01ABC?tab=files');
  });

  test('settings, review, dedup, collections', () => {
    expect(settingsPath()).toBe('/settings');
    expect(settingsPath('paths')).toBe('/settings/books.paths');
    expect(settingsPath('security')).toBe('/settings/books.security');
    expect(reviewLanePath('dupes')).toBe('/books/review?lane=dupes');
    expect(reviewLanePath('authors')).toBe('/books/review?lane=authors');
    expect(reviewPath('lane=authors&view=ai')).toBe('/books/review?lane=authors&view=ai');
    expect(reviewPath('lane=dupes&layer=exact')).toBe('/books/review?lane=dupes&layer=exact');
    expect(reviewPath('lane=repairs&fixer=reconcile.missing-files')).toBe(
      '/books/review?lane=repairs&fixer=reconcile.missing-files',
    );
    expect(reviewPath('book=01ABC')).toBe('/books/review?book=01ABC');
    expect(dedupPath()).toBe('/dedup');
    expect(dedupPath('tab=authors')).toBe('/dedup?tab=authors');
    expect(collectionPath('c-static')).toBe('/books/collections/c-static');
  });

  test('each page path is the one the SPA uses (src/lib/pagePaths.ts)', () => {
    expect(BOOKS_BASE).toBe(APP_BOOKS_BASE);
    const shared = {
      dashboard: pagePaths.dashboard,
      login: pagePaths.login,
      setup: pagePaths.setup,
      tempLogin: pagePaths.tempLogin,
      invite: pagePaths.invite,
      settings: pagePaths.settings,
      diagnostics: pagePaths.diagnostics,
      operations: pagePaths.operations,
      activity: pagePaths.activity,
      library: pagePaths.library,
      series: pagePaths.series,
      authors: pagePaths.authors,
      collections: pagePaths.collections,
      review: pagePaths.review,
      files: pagePaths.files,
    } as const;
    for (const [key, value] of Object.entries(shared)) {
      expect(paths[key as keyof typeof shared], `paths.${key}`).toBe(value);
    }
    expect(settingsPath('paths')).toBe(settingsPanelPath('paths'));
  });

  // Same source and flags as the regex literals a spec would write by hand.
  test('URL patterns', () => {
    const same = (actual: RegExp, expected: RegExp) => {
      expect(actual.source).toBe(expected.source);
      expect(actual.flags).toBe(expected.flags);
    };
    same(urlEndsWith(paths.dashboard), /\/$/);
    same(urlEndsWith(paths.login), /\/login$/);
    same(urlEndsWith(paths.library), /\/books\/library$/);
    same(urlEndsWith(collectionPath('c-static')), /\/books\/collections\/c-static$/);
    same(urlReaches(paths.library), /.*\/books\/library/);
    same(urlReaches(paths.settings), /.*\/settings/);
    same(urlContains(bookPath('b1')), /\/books\/library\/b1/);
    same(urlContainsAny([paths.operations, paths.activity]), /\/(activity|activity)/);
    expect(urlGlob(paths.login)).toBe('**/login');
  });

  test('URL patterns match and refuse the right addresses', () => {
    expect(urlEndsWith(paths.dashboard).test('http://x.test/')).toBe(true);
    expect(urlEndsWith(paths.dashboard).test('http://x.test/books/library')).toBe(false);
    expect(urlEndsWith(paths.library).test('http://x.test/books/library')).toBe(true);
    expect(urlEndsWith(paths.library).test('http://x.test/library')).toBe(false);
    expect(urlContainsAny([paths.operations, paths.activity]).test('http://x.test/activity')).toBe(true);
    expect(urlContainsAny([paths.operations, paths.activity]).test('http://x.test/books/library')).toBe(false);
  });
});

test.describe('paths: no spec spells a page path out', () => {
  const sources = [
    ...readdirSync(E2E_DIR).filter((f) => f.endsWith('.spec.ts')),
    ...readdirSync(join(E2E_DIR, 'utils')).map((f) => join('utils', f)),
  ]
    .filter((f) => f.endsWith('.ts'))
    .filter((f) => !/(^|\/)(paths\.spec|paths|pathLiteralGuard)\.ts$/.test(f))
    .sort();

  test('the scan reads the specs', () => {
    expect(sources.length).toBeGreaterThan(40);
    expect(sources).toContain('library-browser.spec.ts');
    expect(sources).toContain(join('utils', 'setup-modes.ts'));
  });

  test('every spec takes its page paths from utils/paths', () => {
    const raw = sources.flatMap((file) =>
      findRawPagePaths(readFileSync(join(E2E_DIR, file), 'utf8')).map((hit) => `${file}:${hit.line}  ${hit.text}`),
    );
    expect(raw, 'raw page-path literals; use utils/paths').toEqual([]);
  });

  test('the guard catches each shape', () => {
    const bad = [
      "await page.goto('/library');",
      'await page.goto(`/library/${id}`);',
      "await page.goto(opts.url ?? '/review?lane=authors');",
      'await page.goto(\n  "/settings#paths",\n);',
      'await expect(page).toHaveURL(/\\/dashboard$/);',
      'await expect(page).toHaveURL(/.*\\/settings/);',
      "await page.waitForURL('**/login');",
      'await page.waitForURL(/.*\\/settings/, { timeout: 5000 });',
      "await expectFinalUrl(page, '/review?lane=dupes');",
      'page.locator(`a[href="/library/${id}"]`)',
      "expect(pageUrl).toContain('/settings');",
    ];
    for (const source of bad) {
      expect(findRawPagePaths(source), source).toHaveLength(1);
    }
  });

  test('the guard allows what names no page', () => {
    const fine = [
      'await page.goto(paths.library);',
      'await page.goto(libraryPath(`limit=${n}`));',
      "await page.goto(baseURL || 'http://localhost:5173');",
      'await page.goto(initialURL, { waitUntil: "domcontentloaded" });',
      'await expect(page).toHaveURL(/band=CERTAIN/);',
      'await expect(page).toHaveURL(/[?&]layer=acoustid(&|$)/);',
      'await expect(page).toHaveURL(expectedUrl, { timeout: 3000 });',
      "await page.route('**/api/v1/audiobooks**', handler);",
      "expect(url).toContain('sort=author');",
      "const key = url.pathname.split('/').pop();",
    ];
    for (const source of fine) {
      expect(findRawPagePaths(source), source).toEqual([]);
    }
  });
});
