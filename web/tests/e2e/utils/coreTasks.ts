// file: web/tests/e2e/utils/coreTasks.ts
// version: 1.0.0
// guid: 3c8f1d62-9a4e-4b07-b5e1-7d20c6a9f4e3
// last-edited: 2026-12-06

// Mock helpers for core's task routes (/api/core/v1/tasks), which the SPA reads
// every operation from since F5-18 step 6. A spec names a run the way the page
// shows it (a def id and a legacy status); these turn that into the core run
// (tasks.RunPayload) the client reads, so fixtures written against the old
// /api/v1/operations shapes still read naturally.

import { CORE_STATE_OF } from '../../../src/test/coreRuns';

export const CORE_TASKS = '/api/core/v1/tasks';

/** A Playwright glob for one of core's task routes, e.g. coreTaskGlob('/timeline*'). */
export const coreTaskGlob = (suffix: string): string => `**${CORE_TASKS}${suffix}`;

/** The T4 table: HEAD def ids that are core kinds (the rest are books.<id>). */
const CORE_KIND_OF_DEF: Record<string, string> = {
  'maintenance.db-optimize': 'core.storage.compact',
  'maintenance.db-census-exact': 'core.storage.census',
  'maintenance.purge-old-logs': 'core.log.journal.prune',
  'maintenance.throttle-reset': 'core.integrations.release-holds',
  'diagnostics.export': 'core.diagnostics.export',
  'maintenance.window': 'core.window.nightly',
};

/** The kind a def id starts (services/coreTasks.kindForDef, minus aliases and repairs). */
export function coreKindOf(defId: string): string {
  if (defId.startsWith('books.') || defId.startsWith('core.')) return defId;
  return CORE_KIND_OF_DEF[defId] ?? `books.${defId}`;
}

/** The def id a POST /definitions/{kind}/runs names (coreKindOf's inverse). */
export function defIdOfKind(kind: string): string {
  const core = Object.entries(CORE_KIND_OF_DEF).find(([, k]) => k === kind);
  if (core) return core[0];
  if (kind === 'books.library.scan-full') return 'library.scan';
  return kind.startsWith('books.') ? kind.slice('books.'.length) : kind;
}

const ENDED = new Set(['succeeded', 'failed', 'canceled', 'timed_out', 'interrupted_dropped']);

/**
 * A core run from a fixture row in any of the shapes the specs use: the v2 row
 * (def_id, progress_current, progress_message, error_message), the legacy v1 row
 * (type, progress, total, message) or a core run already (kind, state). A status
 * of 'error' is a failed run.
 */
export function coreRunFrom(row: Record<string, unknown>): Record<string, unknown> {
  if (typeof row.kind === 'string' && typeof row.state === 'string') return row;
  const status = String(row.status ?? 'running');
  const state = status === 'error' ? 'failed' : (CORE_STATE_OF[status] ?? status);
  const defId = String(row.def_id ?? row.type ?? 'library.scan');
  const current = row.progress_message ?? row.message;
  const reason = row.error_message;
  const created = String(row.queued_at ?? row.created_at ?? new Date().toISOString());
  return {
    id: String(row.id),
    kind: coreKindOf(defId),
    mode: 'live',
    state,
    held: false,
    actor: {},
    trigger: 'manual',
    created,
    ...(row.started_at ? { started: row.started_at } : {}),
    ...(ENDED.has(state) ? { finished: row.completed_at ?? created } : {}),
    done: Number(row.progress_current ?? row.progress ?? 0),
    total: Number(row.progress_total ?? row.total ?? 0),
    ...(current ? { current: String(current) } : {}),
    ...(reason ? { reason: String(reason) } : {}),
    ...(row.parent_id ? { parent: row.parent_id } : {}),
  };
}

/** A fulfil body for GET /timeline. */
export function coreTimelineBody(rows: Array<Record<string, unknown>>) {
  return {
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ runs: rows.map(coreRunFrom) }),
  };
}

/** A fulfil body for GET /runs/{id}. */
export function coreRunBody(row: Record<string, unknown>) {
  return {
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify(coreRunFrom(row)),
  };
}

/** A fulfil body for POST /definitions/{kind}/runs: a new run (202). */
export function coreStartedBody(id: string, kind: string, status = 202) {
  return {
    status,
    contentType: 'application/json',
    body: JSON.stringify({ id, kind }),
  };
}

/** A core Problem answer, the shape services/coreTasks reads an error from. */
export function coreProblemBody(status: number, detail: string) {
  return {
    status,
    contentType: 'application/problem+json',
    body: JSON.stringify({ type: 'about:blank', title: detail, status, detail }),
  };
}

/** The kind in a /definitions/{kind}/runs path, or null. */
export function startedKindOf(pathname: string): string | null {
  const m = pathname.match(/\/api\/core\/v1\/tasks\/definitions\/([^/]+)\/runs$/);
  return m ? decodeURIComponent(m[1]) : null;
}
