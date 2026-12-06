// file: web/src/mobile/paths.ts
// version: 1.0.0
// guid: e5d1545e-8383-47ef-b1f9-16e5c8776838
// last-edited: 2026-12-06
//
// Path helpers for the /m mobile admin shell, kept out of MobileApp.tsx so
// App.tsx can test a path without pulling the lazy mobile chunk into the main
// bundle.

export const MOBILE_BASE = '/m';

/** isMobilePath reports whether a path belongs to the /m mobile admin shell. */
export function isMobilePath(pathname: string): boolean {
  return pathname === MOBILE_BASE || pathname.startsWith(`${MOBILE_BASE}/`);
}

/** The bottom-tab roots, in tab order. */
export const MOBILE_TAB_PATHS = [MOBILE_BASE, `${MOBILE_BASE}/review`, `${MOBILE_BASE}/dupes`, `${MOBILE_BASE}/ops`];

/**
 * activeTab picks the tab whose path is the longest prefix of `pathname`. A
 * path under no tab (a book detail page) highlights Home.
 */
export function activeTab(pathname: string): string {
  let best = MOBILE_BASE;
  for (const p of MOBILE_TAB_PATHS) {
    if ((pathname === p || pathname.startsWith(`${p}/`)) && p.length > best.length) best = p;
  }
  return best;
}
