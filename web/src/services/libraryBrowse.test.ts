// file: web/src/services/libraryBrowse.test.ts
// guid: a32e7e2b-8d2b-4849-8239-5f7b72c569d6
//
// The folder picker's adapter over core's library browse route: host paths in,
// (root, rel) on the wire, host paths out; roots with no host path are not offered.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { coreJson, coreProblem, stubCoreFetch } from '../test/coreFetch';
import { browseLibrary, locate, resetLibraryBrowseClientForTest } from './libraryBrowse';

vi.mock('./api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('./api')>()),
  getImportPaths: vi.fn(async () => [
    { id: 7, path: '/media/drop/', name: 'Drop', enabled: true, created_at: '', book_count: 0 },
  ]),
  getSystemStorage: vi.fn(async () => ({ path: '/library/gotham' })),
}));

const ROOTS = {
  roots: [
    { id: 'books-library', name: 'Library', role: 'library', path: 'books-library:' },
    { id: 'import-7', name: 'Drop', role: 'import', path: 'import-7:' },
    // A root books has no host path for: not offered.
    { id: 'downloads', name: 'Downloads', role: 'download', path: 'downloads:' },
  ],
};

describe('libraryBrowse', () => {
  beforeEach(() => resetLibraryBrowseClientForTest());
  afterEach(() => {
    vi.unstubAllGlobals();
    resetLibraryBrowseClientForTest();
  });

  it('lists the roots with host paths at /', async () => {
    const { calls } = stubCoreFetch({ 'GET /library/browse': () => coreJson(ROOTS) });
    const out = await browseLibrary('/');
    expect(out.path).toBe('/');
    expect(out.items).toEqual([
      { name: 'Library', path: '/library/gotham', is_dir: true },
      { name: 'Drop', path: '/media/drop', is_dir: true },
    ]);
    expect(calls.map((c) => c.path)).toEqual(['/library/browse']);
  });

  it('lists a directory inside a root by root and rel, and answers host paths', async () => {
    const { calls } = stubCoreFetch({
      'GET /library/browse': (call) =>
        call.path === '/library/browse'
          ? coreJson(ROOTS)
          : coreJson({
              root: 'books-library',
              rel: 'Pratchett',
              parent: { root: 'books-library', rel: '' },
              entries: [{ name: 'Mort', rel: 'Pratchett/Mort', is_dir: true }],
            }),
    });
    const out = await browseLibrary('/library/gotham/Pratchett/');
    expect(calls[1].path).toBe('/library/browse?root=books-library&rel=Pratchett');
    expect(out).toEqual({
      path: '/library/gotham/Pratchett',
      items: [{ name: 'Mort', path: '/library/gotham/Pratchett/Mort', is_dir: true }],
      count: 1,
    });
  });

  it('lists the roots for a path outside every root', async () => {
    const { calls } = stubCoreFetch({ 'GET /library/browse': () => coreJson(ROOTS) });
    const out = await browseLibrary('/etc');
    expect(out.path).toBe('/');
    expect(calls).toHaveLength(1);
  });

  it("throws the server's reason on a refusal", async () => {
    stubCoreFetch({
      'GET /library/browse': () => coreProblem(403, 'permission_denied', 'this needs core:library.browse'),
    });
    await expect(browseLibrary('/')).rejects.toThrow(
      'Failed to browse the library: this needs core:library.browse'
    );
  });

  it('locates the deepest root and does not match a sibling prefix', () => {
    const roots = [
      { id: 'a', name: 'a', hostPath: '/srv' },
      { id: 'b', name: 'b', hostPath: '/srv/books' },
    ];
    expect(locate(roots, '/srv/books/x')).toEqual({ root: roots[1], rel: 'x' });
    expect(locate(roots, '/srv/booksX')).toEqual({ root: roots[0], rel: 'booksX' });
    expect(locate(roots, '/var')).toBeNull();
  });
});
