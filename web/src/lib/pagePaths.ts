// file: web/src/lib/pagePaths.ts
// guid: 3490fcd2-0e40-4aac-839c-d75f446621f3

// The ONE place the SPA names a page URL. Every link, navigate() call and route
// path takes its page path from here, so moving the audiobook pages under
// /books/ at shell adoption (F9-03, spec 07 §7.11) is a change to this file and
// not to ~60 components. pagePaths.guard.test.ts fails when a component spells a
// page path out again. The e2e twin is tests/e2e/utils/paths.ts.
//
// API routes (`/api/v1/...`) are not page URLs and never come from here. The
// mobile app keeps its own base (mobile/paths.ts).

/** Where the audiobook (books module) pages live. F9-03 sets '/books'. */
export const BOOKS_BASE = '/books';

/** Each page's path, query and hash left off. */
export const pagePaths = {
  // Shell-classified pages (07 §7.11): they stay unprefixed when the shell adopts them.
  dashboard: '/',
  login: '/login',
  tempLogin: '/login/temp',
  invite: '/invite',
  setup: '/setup',
  settings: '/settings',
  system: '/system',
  diagnostics: '/system',
  activity: '/activity',
  operations: '/activity',
  users: '/users',
  // The audiobook pages.
  library: `${BOOKS_BASE}/library`,
  fingerprints: `${BOOKS_BASE}/fingerprints`,
  works: `${BOOKS_BASE}/works`,
  files: `${BOOKS_BASE}/files`,
  series: `${BOOKS_BASE}/series`,
  authors: `${BOOKS_BASE}/authors`,
  playlists: `${BOOKS_BASE}/playlists`,
  collections: `${BOOKS_BASE}/collections`,
  versions: `${BOOKS_BASE}/versions`,
  review: `${BOOKS_BASE}/review`,
} as const;

/**
 * Former dedup addresses that redirect into the Review workspace (DedupRedirect).
 * They are legacy addresses, not pages; the shell flip drops them (no old-URL
 * redirect, D13).
 */
export const LEGACY_DEDUP_LABELS_PATH = '/dedup/labels';
export const LEGACY_DEDUP_PATHS = [
  '/authors/dedup',
  '/books/dedup',
  '/dedup',
  LEGACY_DEDUP_LABELS_PATH,
] as const;

/** `path` plus `?query` when there is one. `query` has no leading `?`. */
export function withQuery(path: string, query?: string): string {
  return query ? `${path}?${query}` : path;
}

/** One book's detail page. The id is URL-encoded. */
export function bookPath(id: string | number, query?: string): string {
  return withQuery(`${pagePaths.library}/${encodeURIComponent(String(id))}`, query);
}

/** One author's page. */
export function authorPath(id: string | number): string {
  return `${pagePaths.authors}/${encodeURIComponent(String(id))}`;
}

/** One playlist's page. */
export function playlistPath(id: string | number): string {
  return `${pagePaths.playlists}/${encodeURIComponent(String(id))}`;
}

/** One collection's page. */
export function collectionPath(id: string | number): string {
  return `${pagePaths.collections}/${encodeURIComponent(String(id))}`;
}

/** One books settings panel (the shell's /settings/<module>.<panel>). */
export function settingsPanelPath(panelId: string): string {
  return `${pagePaths.settings}/books.${panelId}`;
}

/** The Activity page focused on one operation. */
export function activityOpPath(operationId: string): string {
  return withQuery(pagePaths.activity, `op=${encodeURIComponent(operationId)}`);
}
