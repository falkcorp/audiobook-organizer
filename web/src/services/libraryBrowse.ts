// file: web/src/services/libraryBrowse.ts
// guid: acd58b7b-4e11-4da2-93a6-c76d22bf816b

// The server-side folder picker over core's library browse route
// (GET /api/core/v1/library/browse). HEAD's GET /api/v1/filesystem/browse and
// /filesystem/home are deleted at the F7-09 flip (R20).
//
// Core's route answers in root terms, never host paths: without root it lists
// the registered roots ({roots: [{id, name, role, path}]}), with root and rel
// the directories directly under that path ({root, rel, parent, entries}).
// Every caller of the picker hands the chosen path to a books route that takes
// a host path (an import path, the library path, a relocation target), so this
// adapter speaks host paths and maps them to and from (root, rel) through the
// roots' host paths books still serves:
//   - books-library: GET /api/v1/system/storage's path,
//   - import-<n>: GET /api/v1/import-paths, entry n (roots.RootIDFor).
// A root with no known host path (a download root) is not offered.
//
// Inside a root the listing carries what HEAD's picker showed (R33): with
// files=true the regular files too, with size and mod_time; excluded on a
// folder that holds books' .jabexclude marker; and the root's disk figures
// (readable, writable, total and free bytes). HEAD's library_bytes chip has no
// source: HEAD's own route never served it.
//
// What the route cannot do, and so the picker cannot: browse outside a
// registered root (R23: operator-only, no route yet). "/" or any path outside
// every root lists the roots.

import { createCoreClient, readPageBuildId, type CoreClient, type Problem } from '@mediacore/api-client';
import type { BrowseEntry, BrowseResult } from '@mediacore/ui-kit';
import { ApiError } from './apiError';
import { getImportPaths, getSystemStorage } from './api';

export const LIBRARY_BROWSE_PATH = '/api/core/v1/library/browse';
const LIBRARY_ROOT_ID = 'books-library';
const IMPORT_ROOT_PREFIX = 'import-';
/** A listing that has not answered in this long is given up on. */
export const BROWSE_TIMEOUT_MS = 30_000;

interface CoreRoot {
  id: string;
  name: string;
  role?: string;
  path?: string;
}

interface CoreListing {
  root: string;
  rel: string;
  entries?: Array<{
    name: string;
    rel: string;
    is_dir: boolean;
    size?: number;
    mod_time?: number;
    excluded?: boolean;
  }> | null;
  truncated?: boolean;
  disk?: { readable: boolean; writable: boolean; total_bytes?: number; free_bytes?: number } | null;
}

/** What one listing asks for beyond the directories. */
export interface BrowseOptions {
  /** List the files beside the directories (core's files=true). */
  files?: boolean;
}

/** A registered root with the host path books knows it by. */
export interface HostRoot {
  id: string;
  name: string;
  hostPath: string;
}

let client: CoreClient | undefined;
function core(): CoreClient {
  client ??= createCoreClient({ buildId: readPageBuildId(), shell: false });
  return client;
}

/** Drops the cached client; tests only. */
export function resetLibraryBrowseClientForTest(): void {
  client = undefined;
}

function trimSlash(p: string): string {
  return p.length > 1 ? p.replace(/\/+$/, '') : p;
}

async function getBrowse<T>(query: { root?: string; rel?: string; files?: 'true' }): Promise<T> {
  const { data, error, response } = (await core().GET(LIBRARY_BROWSE_PATH as '/api/core/v1/library/browse', {
    params: { query },
    signal: AbortSignal.timeout(BROWSE_TIMEOUT_MS),
  })) as { data?: unknown; error?: Problem; response: Response };
  if (!response.ok) {
    const reason = error?.detail?.trim() || error?.title?.trim() || `HTTP ${response.status}`;
    throw new ApiError(`Failed to browse the library: ${reason}`, response.status, error);
  }
  return data as T;
}

/**
 * The registered roots that have a host path, in the order core lists them.
 * The import paths and the library path are read alongside core's roots; a
 * failure of either read leaves its roots out rather than failing the picker.
 */
export async function listHostRoots(): Promise<HostRoot[]> {
  const timeout = AbortSignal.timeout(BROWSE_TIMEOUT_MS);
  const [roots, imports, storage] = await Promise.all([
    getBrowse<{ roots?: CoreRoot[] | null }>({}),
    getImportPaths(timeout).catch(() => []),
    getSystemStorage().catch(() => null),
  ]);
  const importById = new Map(imports.map((p) => [`${IMPORT_ROOT_PREFIX}${p.id}`, p.path]));
  const out: HostRoot[] = [];
  for (const r of roots?.roots ?? []) {
    const hostPath = r.id === LIBRARY_ROOT_ID ? storage?.path : importById.get(r.id);
    if (hostPath) out.push({ id: r.id, name: r.name || r.id, hostPath: trimSlash(hostPath) });
  }
  return out;
}

/** The root that holds hostPath (the deepest one when roots nest) and the root-relative path. */
export function locate(roots: readonly HostRoot[], hostPath: string): { root: HostRoot; rel: string } | null {
  const p = trimSlash(hostPath);
  let best: { root: HostRoot; rel: string } | null = null;
  for (const root of roots) {
    const base = root.hostPath;
    let rel: string | null = null;
    if (p === base) rel = '';
    else if (p.startsWith(base === '/' ? '/' : `${base}/`)) rel = p.slice(base === '/' ? 1 : base.length + 1);
    if (rel !== null && (!best || root.hostPath.length > best.root.hostPath.length)) best = { root, rel };
  }
  return best;
}

function joinHost(base: string, rel: string): string {
  if (!rel) return base;
  return base === '/' ? `/${rel}` : `${base}/${rel}`;
}

/**
 * Lists hostPath for ServerFileBrowser. Inside a root: its directories (and
 * with files its files), with host paths, exclusion marks and the root's disk
 * figures. Anywhere else ("/" included): the roots themselves, as "/".
 * The roots are read again on each call so a root added meanwhile shows up.
 */
export async function browseLibrary(hostPath: string, opts: BrowseOptions = {}): Promise<BrowseResult> {
  const roots = await listHostRoots();
  const at = locate(roots, hostPath || '/');
  if (!at) {
    const items: BrowseEntry[] = roots.map((r) => ({ name: r.name, path: r.hostPath, is_dir: true }));
    return { path: '/', items, count: items.length };
  }
  const listing = await getBrowse<CoreListing>({
    root: at.root.id,
    ...(at.rel ? { rel: at.rel } : {}),
    ...(opts.files ? { files: 'true' as const } : {}),
  });
  const items: BrowseEntry[] = (listing?.entries ?? []).map((e) => {
    const item: BrowseEntry = {
      name: e.name,
      path: joinHost(at.root.hostPath, e.rel),
      is_dir: e.is_dir,
      excluded: e.is_dir ? e.excluded === true : false,
    };
    if (!e.is_dir) {
      if (e.size !== undefined) item.size = e.size;
      if (e.mod_time !== undefined) item.mod_time = e.mod_time;
    }
    return item;
  });
  const disk = listing?.disk;
  return {
    path: joinHost(at.root.hostPath, listing?.rel ?? at.rel),
    items,
    count: items.length,
    ...(disk
      ? {
          disk_info: {
            exists: true,
            readable: disk.readable,
            writable: disk.writable,
            ...(disk.total_bytes !== undefined ? { total_bytes: disk.total_bytes } : {}),
            ...(disk.free_bytes !== undefined ? { free_bytes: disk.free_bytes } : {}),
          },
        }
      : {}),
  };
}
