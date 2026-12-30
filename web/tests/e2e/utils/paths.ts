// file: web/tests/e2e/utils/paths.ts
// guid: 2f91cdd9-a45d-4e62-b0e4-9fef67c93920

// The ONE place the e2e specs name an SPA page URL. `page.goto`, `toHaveURL`,
// `waitForURL` and the final-URL helpers take their paths from here, so moving
// the pages is a change to this file and not to ~50 specs. paths.spec.ts pins
// every value, checks each one against the app's own table
// (src/lib/pagePaths.ts), and fails when a spec spells a page path out again.
//
// Since F9-03 the platform shell owns the page (spec 07 section 7.11): Home,
// Settings, System (the diagnostics are widgets on it), Activity and Users are
// the shell's and stay unprefixed; the audiobook pages are under /books/. A
// books settings panel is /settings/books.<id>.
//
// API mock routes (`**/api/v1/**`) are NOT page URLs and stay in their specs.

/** Where the audiobook (books module) pages live; src/lib/pagePaths.ts BOOKS_BASE. */
export const BOOKS_BASE = '/books';

/** Each page's path, query and hash left off. */
export const paths = {
  home: '/',
  // ABO's Dashboard is the shell's Home.
  dashboard: '/',
  login: '/login',
  // The shell's first-run page: creates the first administrator while no user exists.
  setup: '/setup',
  library: `${BOOKS_BASE}/library`,
  settings: '/settings',
  // ABO's Diagnostics page is widgets on the shell's System page.
  diagnostics: '/system',
  collections: `${BOOKS_BASE}/collections`,
  series: `${BOOKS_BASE}/series`,
  authors: `${BOOKS_BASE}/authors`,
  // ABO's Operations page is the shell's Activity page.
  operations: '/activity',
  activity: '/activity',
  review: `${BOOKS_BASE}/review`,
  chapters: `${BOOKS_BASE}/chapters`,
  files: `${BOOKS_BASE}/files`,
  // Former dedup addresses. The server redirects them into Review
  // (internal/books/ui_redirects.go), as the client did before F9-03.
  dedup: '/dedup',
  dedupLabels: '/dedup/labels',
  authorsDedup: '/authors/dedup',
  booksDedup: '/books/dedup',
  // One-time-token link pages: the token rides in the fragment (F4-08).
  invite: '/invite',
  tempLogin: '/login/temp',
  // The retired query-string form of the temp-login link (deleted at the F4-08 flip).
  legacyTempLogin: '/auth/temp-login',
} as const;

/** The phone app's review pages (src/mobile/paths.ts). `oldApply` is the tab the match list had. */
export const phonePaths = {
  review: `${BOOKS_BASE}/m/review`,
  matches: `${BOOKS_BASE}/m/review/metadata`,
  oldApply: `${BOOKS_BASE}/m/apply`,
} as const;

/** `path` plus `?query` when there is one. `query` has no leading `?`. */
function withQuery(path: string, query?: string): string {
  return query ? `${path}?${query}` : path;
}

/** The library list, optionally with a query string (`sort=title&order=asc`). */
export function libraryPath(query?: string): string {
  return withQuery(paths.library, query);
}

/** One book's detail page, optionally with a query string (`tab=files`). */
export function bookPath(id: string, query?: string): string {
  return withQuery(`${paths.library}/${id}`, query);
}

/** Settings, optionally at a books panel (`paths` gives `/settings/books.paths`). */
export function settingsPath(panel?: string): string {
  return panel ? `${paths.settings}/books.${panel}` : paths.settings;
}

/** The File Browser opened at a server folder. */
export function filesPath(folder: string): string {
  return withQuery(paths.files, `path=${encodeURIComponent(folder)}`);
}

/** The review page with a query string (`lane=dupes&layer=exact`). */
export function reviewPath(query: string): string {
  return withQuery(paths.review, query);
}

/** A review lane (`lane=authors`). */
export function reviewLanePath(lane: string): string {
  return reviewPath(`lane=${lane}`);
}

/** The former dedup address, optionally with a query string (`tab=authors`); NotFound since F9-03. */
export function dedupPath(query?: string): string {
  return withQuery(paths.dedup, query);
}

/** One collection's page. */
export function collectionPath(id: string): string {
  return `${paths.collections}/${id}`;
}

/** An invite link as minted after the flip: the token in the fragment, never in the path or query. */
export function inviteLinkPath(token: string): string {
  return `${paths.invite}#token=${token}`;
}

/** The retired path-form invite link, `/invite/<token>`; it opens no invite. */
export function legacyInviteLinkPath(token: string): string {
  return `${paths.invite}/${token}`;
}

/** A temp-login link as minted after the flip: the token in the fragment. */
export function tempLoginLinkPath(token: string): string {
  return `${paths.tempLogin}#token=${token}`;
}

/** The retired query-string temp-login link, `/auth/temp-login?token=`; it signs nobody in. */
export function legacyTempLoginLinkPath(token: string): string {
  return `${paths.legacyTempLogin}?token=${token}`;
}

/** Escape `text` for use inside a RegExp source. */
function escapeRegExp(text: string): string {
  return text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

/** Matches a URL that ENDS with `path` (`/\/login$/`). */
export function urlEndsWith(path: string): RegExp {
  return new RegExp(`${escapeRegExp(path)}$`);
}

/** Matches a URL that CONTAINS `path` anywhere (`/\/books\/library\/b1/`). */
export function urlContains(path: string): RegExp {
  return new RegExp(escapeRegExp(path));
}

/** Matches any URL up to and including `path` (`/.*\/settings/`). */
export function urlReaches(path: string): RegExp {
  return new RegExp(`.*${escapeRegExp(path)}`);
}

/** Matches a URL that contains any one of `list` (`/\/(operations|activity)/`). */
export function urlContainsAny(list: readonly string[]): RegExp {
  return new RegExp(`/(${list.map((p) => escapeRegExp(p.replace(/^\//, ''))).join('|')})`);
}

/** A glob for `waitForURL`: any origin, then `path` (`**\/login`). */
export function urlGlob(path: string): string {
  return `**${path}`;
}
