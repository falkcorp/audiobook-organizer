// file: web/src/services/coreTasks.ts
// guid: 0c7e4b19-58a2-4d36-9f1e-a3b6c2d8e471

// The SPA's client for core's task routes (/api/core/v1/tasks, F5-18 step 6). It
// replaces HEAD's /api/v1/operations/{timeline,events,v2*,pause,resume},
// /api/v1/op-defs*, /api/v1/tasks* and /api/v1/maintenance-window/{run,status},
// which the tasks flip deletes (they answer 404 under it).
//
// Three jobs:
//  1. The requests, through the generated @mediacore/api-client (its build check,
//     deadline and session-ending 401 handling). core/openapi/core.json documents
//     these routes without request or response schemas, so the bodies and the
//     query strings are typed here by hand from core/internal/taskhttp.
//  2. The kind of a start. The SPA names work by HEAD def id ('library.scan',
//     'dedup.run-all', ...); core runs kinds. kindForDef applies the kind-rename
//     rules (internal/books/kindrename) the server's own bridge applies,
//     and kindForDef.core.test.ts checks every def id against the Go table.
//  3. The run as the SPA's operation row (operationFromRun): core's run state as
//     the SPA's legacy status (legacyStatusOf, utils/runStatus.ts) and the kind
//     back as a def id, so the pages, the bell and the pollers keep their shape.
//
// No event stream yet (F6): callers poll.

import { ALIAS_KIND_OF_DEF } from './coreTaskAliases';
import {
  createCoreClient,
  readPageBuildId,
  type CoreClient,
  type Problem,
} from '@mediacore/api-client';
import type { TaskRunStateName, TaskRunWire } from '@mediacore/shell';
import { ApiError } from './apiError';
import type { OperationV2Status } from '../utils/runStatus';

// --- transport ---------------------------------------------------------------

let client: CoreClient | undefined;

function core(): CoreClient {
  client ??= createCoreClient({ buildId: readPageBuildId(), shell: false });
  return client;
}

/** Drops the cached client; tests only. */
export function resetCoreTasksClientForTest(): void {
  client = undefined;
}

interface Settled {
  data?: unknown;
  error?: Problem;
  response: Response;
}

function problemMessage(problem: Problem | undefined, fallback: string): string {
  const field = problem?.errors?.find((e) => e.message?.trim())?.message.trim();
  return problem?.detail?.trim() || field || problem?.title?.trim() || fallback;
}

function retryAfterMs(response: Response): number | undefined {
  const seconds = Number(response.headers?.get?.('Retry-After'));
  return Number.isFinite(seconds) && seconds > 0 ? Math.round(seconds * 1000) : undefined;
}

async function settle<T>(p: Promise<unknown>, fallback: string): Promise<T> {
  const { data, error, response } = (await p) as Settled;
  if (!response.ok) {
    throw new ApiError(
      problemMessage(error, fallback),
      response.status,
      error,
      retryAfterMs(response)
    );
  }
  return data as T;
}

type Query = Record<string, string | number | readonly string[] | undefined>;

/** The query string of q; repeated keys for an array (?kind=a&kind=b), as taskhttp reads them. */
export function queryString(q: Query): string {
  const sp = new URLSearchParams();
  for (const [k, v] of Object.entries(q)) {
    if (v === undefined || v === '') continue;
    if (Array.isArray(v)) for (const each of v) sp.append(k, each);
    else sp.append(k, String(v));
  }
  return sp.toString();
}

// The generated operations carry no parameters or bodies (see the header), so a
// query goes through querySerializer and a body is passed untyped.
const withQuery = (q: Query) => ({ querySerializer: () => queryString(q) });
const anyBody = (b: unknown) => b as never;

// --- wire types (core/internal/taskhttp) --------------------------------------

export type { TaskRunWire };

export interface TaskRunsPage {
  runs: TaskRunWire[];
  next_after?: string;
}

/** tasks.LogAppended: one line of a run's log, redacted for the caller. */
export interface TaskLogLine {
  run_id?: string;
  at: string;
  level: string;
  message: string;
  fields?: Record<string, string>;
}

/** definitionDTO. */
export interface TaskDefinitionWire {
  kind: string;
  module: string;
  title: string;
  help?: string;
  shape: string;
  read_only: boolean;
  schedule_key?: string;
  approval?: { plan_required: boolean; max_plan_age_seconds: number };
  can_start: boolean;
  can_approve: boolean;
}

/** tasks.ScheduleConfig. `every` is a Go duration string ("24h", "90m"). */
export interface TaskScheduleConfig {
  enabled: boolean;
  every?: string;
  daily_at?: string;
  cron?: string;
  window?: string;
  order?: number;
  /** 1-100, the higher first inside its window; absent is 50 (tasks.DefaultWindowPriority). */
  priority?: number;
}

/** scheduleDTO. */
export interface TaskScheduleWire {
  kind: string;
  title: string;
  config_key: string;
  schedule: TaskScheduleConfig;
  locked_by?: string;
  /** False when a setting outside this key keeps the timer from starting now. */
  timer_open?: boolean;
  /** The same for the kind's run in the nightly window. */
  window_open?: boolean;
}

export interface TaskPauseWire {
  paused: boolean;
  reason?: string;
  by?: { user_id?: string; auth_method?: string; system?: string };
  at?: string;
}

/** What a start answered: the run, or a debounced hold with no run yet. */
export interface TaskStarted {
  /** The run's id; '' for a debounced start, which made no run. */
  id: string;
  kind: string;
  debounced: boolean;
  /** True when the start folded into a queued run of the kind (or replayed a key): no new run. */
  existing: boolean;
  /** The run's view when the server could read it back. */
  run?: TaskRunWire;
}

// --- kinds ---------------------------------------------------------------------

/** kindrename.CoreKinds (rule 1, the T4 table). */
export const CORE_KIND_OF_DEF: Readonly<Record<string, string>> = {
  'maintenance.db-optimize': 'core.storage.compact',
  'maintenance.db-census-exact': 'core.storage.census',
  'maintenance.purge-old-logs': 'core.log.journal.prune',
  'maintenance.throttle-reset': 'core.integrations.release-holds',
  'diagnostics.export': 'core.diagnostics.export',
  'maintenance.window': 'core.window.nightly',
};

const REPAIRS_PLAN = 'repairs.plan';
const REPAIRS_APPLY = 'repairs.apply';
const REPAIRS_PREFIX = 'books.repairs.';
const RETIRED_PREFIX = 'books.retired.';
const LIBRARY_SCAN = 'library.scan';
const SCAN_FULL_KIND = 'books.library.scan-full';

/** A def id or params that name no kind (a repairs start with no fixer_id). */
export class TaskKindError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'TaskKindError';
  }
}

/**
 * The kind a start of defId with params runs as: kindrename.Resolve then
 * Target.ForRun, minus rule 5 (a retired id is not started; core answers 404 for
 * the books.<id> this returns, which is the right refusal).
 */
export function kindForDef(defId: string, params: Record<string, unknown> = {}): string {
  const coreKind = CORE_KIND_OF_DEF[defId];
  if (coreKind) return coreKind;
  const alias = ALIAS_KIND_OF_DEF[defId];
  if (alias) return alias;
  if (defId === REPAIRS_PLAN || defId === REPAIRS_APPLY) {
    const fixer = params.fixer_id;
    if (typeof fixer !== 'string' || fixer === '') {
      throw new TaskKindError(`a ${defId} start needs a fixer_id`);
    }
    return REPAIRS_PREFIX + fixer;
  }
  if (defId === LIBRARY_SCAN && params.force_update === true && params.include_root_dir === true) {
    return SCAN_FULL_KIND;
  }
  return `books.${defId}`;
}

const DEF_OF_CORE_KIND: Readonly<Record<string, string>> = Object.fromEntries(
  Object.entries(CORE_KIND_OF_DEF).map(([def, kind]) => [kind, def])
);

/**
 * The def id the SPA names a run by: kindForDef's inverse for a canonical id.
 * books.library.scan-full is library.scan, books.repairs.<fixer> is repairs.plan
 * for a preview and repairs.apply for a live run, books.retired.<id> is <id>, a
 * core kind of the T4 table is its HEAD id, and any other kind is itself.
 */
export function defIdForRun(kind: string, mode?: string): string {
  if (DEF_OF_CORE_KIND[kind]) return DEF_OF_CORE_KIND[kind]!;
  if (kind === SCAN_FULL_KIND) return LIBRARY_SCAN;
  if (kind.startsWith(REPAIRS_PREFIX)) return mode === 'preview' ? REPAIRS_PLAN : REPAIRS_APPLY;
  if (kind.startsWith(RETIRED_PREFIX)) return kind.slice(RETIRED_PREFIX.length);
  if (kind.startsWith('books.')) return kind.slice('books.'.length);
  return kind;
}

const MODE_KEYS = new Set(['dry_run', 'dryrun', 'apply']);

/**
 * params without the mode keys core refuses inside params (5T.3.7 rule 1), and
 * the mode to start in, exactly as the server's bridge (books startOnCore and
 * withoutModeKeys) decided it for HEAD's POST /operations/v2: live unless
 * dry_run/dryRun is true, and an `apply` key wins (true live, false preview).
 */
export function splitMode(params: Record<string, unknown>): {
  params: Record<string, unknown>;
  mode: 'preview' | 'live';
} {
  const out: Record<string, unknown> = {};
  let dryRun = false;
  let apply: boolean | undefined;
  for (const [k, v] of Object.entries(params)) {
    if (v === undefined) continue;
    const lk = k.toLowerCase();
    if (!MODE_KEYS.has(lk)) {
      out[k] = v;
      continue;
    }
    if (lk === 'apply') apply = v === true;
    else if (v === true) dryRun = true;
  }
  const mode = apply !== undefined ? (apply ? 'live' : 'preview') : dryRun ? 'preview' : 'live';
  return { params: out, mode };
}

// --- runs as the SPA's rows ----------------------------------------------------

/** Core's run state as the SPA's status (seams.d/F9-05-activity.md, "Legacy status to core state"). */
export function legacyStatusOf(state: TaskRunStateName | string): OperationV2Status | string {
  switch (state) {
    case 'queued':
      return 'queued';
    case 'waiting_deps':
      return 'waiting_deps';
    case 'running':
    case 'stopping':
      return 'running';
    case 'succeeded':
      return 'completed';
    case 'failed':
    case 'timed_out':
      return 'failed';
    case 'canceled':
      return 'canceled';
    case 'interrupted':
      return 'interrupted_restart';
    case 'interrupted_quiesced':
      return 'interrupted_quiesced';
    case 'interrupted_dropped':
      return 'interrupted_dropped';
    case 'awaiting_decision':
      return 'interrupted_ask';
    default:
      // A state this build does not know stays live (utils/runStatus classifies it so).
      return state;
  }
}

// --- reads ---------------------------------------------------------------------

export interface TimelineQuery {
  /** RFC 3339; runs finished at or after it, plus every unfinished run. */
  from?: string;
  to?: string;
  kinds?: readonly string[];
  states?: readonly string[];
  /** 1..1000; the server's default is 100. */
  limit?: number;
}

/** GET /timeline (core:tasks.view). */
export async function getTimeline(
  q: TimelineQuery,
  opts?: { signal?: AbortSignal }
): Promise<TaskRunWire[]> {
  const body = await settle<{ runs?: TaskRunWire[] | null }>(
    core().GET('/api/core/v1/tasks/timeline', {
      ...withQuery({ from: q.from, to: q.to, kind: q.kinds, state: q.states, limit: q.limit }),
      signal: opts?.signal,
    }),
    'Failed to fetch the task timeline'
  );
  return body?.runs ?? [];
}

export interface RunsQuery {
  kinds?: readonly string[];
  states?: readonly string[];
  parent?: string;
  since?: string;
  after?: string;
  limit?: number;
}

/** GET /runs: one page. */
export async function listRuns(
  q: RunsQuery = {},
  opts?: { signal?: AbortSignal }
): Promise<TaskRunsPage> {
  const body = await settle<TaskRunsPage>(
    core().GET('/api/core/v1/tasks/runs', {
      ...withQuery({
        kind: q.kinds,
        state: q.states,
        parent: q.parent,
        since: q.since,
        after: q.after,
        limit: q.limit,
      }),
      signal: opts?.signal,
    }),
    'Failed to list task runs'
  );
  return { runs: body?.runs ?? [], next_after: body?.next_after };
}

/** GET /runs/{id}. */
export async function getRun(id: string, opts?: { signal?: AbortSignal }): Promise<TaskRunWire> {
  const run = await settle<TaskRunWire>(
    core().GET('/api/core/v1/tasks/runs/{id}', { params: { path: { id } }, signal: opts?.signal }),
    'Failed to fetch the run'
  );
  if (!run || typeof run.id !== 'string') {
    throw new Error(`Unexpected response shape from GET /api/core/v1/tasks/runs/${id}`);
  }
  return run;
}

/** GET /runs/{id}/log: the run's first `limit` lines (1..1000). */
export async function getRunLog(id: string, limit = 100): Promise<TaskLogLine[]> {
  const body = await settle<{ lines?: TaskLogLine[] | null }>(
    core().GET('/api/core/v1/tasks/runs/{id}/log', {
      params: { path: { id } },
      ...withQuery({ limit: Math.min(Math.max(1, Math.trunc(limit)), 1000) }),
    }),
    'Failed to fetch the run log'
  );
  return body?.lines ?? [];
}

/** GET /runs/{id}/log?tail=: the run's last `tail` lines (1..1000) and its total line count. */
export async function getRunLogTail(
  id: string,
  tail = 100
): Promise<{ lines: TaskLogLine[]; total: number }> {
  const body = await settle<{ lines?: TaskLogLine[] | null; total?: number }>(
    core().GET('/api/core/v1/tasks/runs/{id}/log', {
      params: { path: { id } },
      ...withQuery({ tail: Math.min(Math.max(1, Math.trunc(tail)), 1000) }),
    }),
    'Failed to fetch the run log'
  );
  const lines = body?.lines ?? [];
  return { lines, total: body?.total ?? lines.length };
}

/**
 * The URL of GET /runs/{id}/log/download: the whole log as a text attachment.
 * A plain link: the browser's download manager streams it with the session
 * cookie, so the page never holds the log.
 */
export function runLogDownloadUrl(id: string): string {
  return `/api/core/v1/tasks/runs/${encodeURIComponent(id)}/log/download`;
}

/** GET /definitions. */
export async function listDefinitions(): Promise<TaskDefinitionWire[]> {
  const body = await settle<{ definitions?: TaskDefinitionWire[] | null }>(
    core().GET('/api/core/v1/tasks/definitions'),
    'Failed to list task definitions'
  );
  return body?.definitions ?? [];
}

/** GET /schedules (core:tasks.manage). */
export async function listSchedules(): Promise<TaskScheduleWire[]> {
  const body = await settle<{ schedules?: TaskScheduleWire[] | null }>(
    core().GET('/api/core/v1/tasks/schedules'),
    'Failed to list task schedules'
  );
  return body?.schedules ?? [];
}

/** PATCH /schedules/{kind}: only the members given change; null removes one. */
export async function updateSchedule(
  kind: string,
  patch: Partial<Record<keyof TaskScheduleConfig, unknown>>
): Promise<TaskScheduleWire> {
  return settle<TaskScheduleWire>(
    core().PATCH('/api/core/v1/tasks/schedules/{kind}', {
      params: { path: { kind } },
      body: anyBody(patch),
    }),
    'Failed to update the schedule'
  );
}

/** GET /pause. */
export async function getPause(): Promise<TaskPauseWire> {
  return settle<TaskPauseWire>(
    core().GET('/api/core/v1/tasks/pause'),
    'Failed to read the pause state'
  );
}

/** POST /pause (core:tasks.manage). */
export async function pause(reason?: string): Promise<TaskPauseWire> {
  return settle<TaskPauseWire>(
    core().POST('/api/core/v1/tasks/pause', { body: anyBody(reason ? { reason } : {}) }),
    'Failed to pause tasks'
  );
}

/** POST /unpause (core:tasks.manage). */
export async function unpause(): Promise<TaskPauseWire> {
  return settle<TaskPauseWire>(core().POST('/api/core/v1/tasks/unpause'), 'Failed to resume tasks');
}

// --- control -------------------------------------------------------------------

function idempotencyKey(): string {
  const rand =
    typeof globalThis.crypto?.randomUUID === 'function'
      ? globalThis.crypto.randomUUID().replace(/-/g, '')
      : `${Date.now().toString(36)}${Math.random().toString(36).slice(2)}`;
  return `spa-${rand}`.slice(0, 128);
}

/**
 * POST /definitions/{kind}/runs. One Idempotency-Key per call, so a request the
 * browser retries after a lost answer replays the same run instead of a second.
 */
export async function startKind(
  kind: string,
  opts: { params?: Record<string, unknown>; mode?: 'preview' | 'live'; window?: string } = {},
  failureMessage = 'Failed to start the task'
): Promise<TaskStarted> {
  const body: Record<string, unknown> = {};
  if (opts.mode) body.mode = opts.mode;
  if (opts.window) body.window = opts.window;
  if (opts.params && Object.keys(opts.params).length > 0) body.params = opts.params;
  const settled = core().POST('/api/core/v1/tasks/definitions/{kind}/runs', {
    params: { path: { kind } },
    headers: { 'Idempotency-Key': idempotencyKey() },
    body: anyBody(body),
  });
  const answer = await settle<Partial<TaskRunWire> & { debounced?: boolean }>(
    settled,
    failureMessage
  );
  if (answer?.debounced) return { id: '', kind, debounced: true, existing: false };
  // 202 is a new run; 200 is a start that folded into a queued run of the kind.
  const existing = (await settled).response.status === 200;
  const id = typeof answer?.id === 'string' ? answer.id : '';
  const run = typeof answer?.state === 'string' ? (answer as TaskRunWire) : undefined;
  return { id, kind, debounced: false, existing, run };
}

/** Starts the kind a HEAD def id maps to, with dry_run/apply turned into the start's mode. */
export async function startDef(
  defId: string,
  params: Record<string, unknown> = {},
  failureMessage?: string
): Promise<TaskStarted> {
  const kind = kindForDef(defId, params);
  const split = splitMode(params);
  // A repairs plan always previews and an apply is always live (kindrename ForRun).
  const mode = defId === REPAIRS_PLAN ? 'preview' : defId === REPAIRS_APPLY ? 'live' : split.mode;
  return startKind(kind, { params: split.params, mode }, failureMessage);
}

/** POST /runs/{id}/cancel. */
export async function cancelRun(id: string): Promise<void> {
  await settle(
    core().POST('/api/core/v1/tasks/runs/{id}/cancel', { params: { path: { id } } }),
    'Failed to cancel the run'
  );
}

/** DELETE /runs/{id}: a finished run and its records. 409 while it is not finished. */
export async function discardRun(id: string): Promise<void> {
  await settle(
    core().DELETE('/api/core/v1/tasks/runs/{id}', { params: { path: { id } } }),
    'Failed to discard the run'
  );
}

/** POST /runs/{id}/decide on a run awaiting a decision. Answers the run as it now stands. */
export async function decideRun(
  id: string,
  decision: 'resume' | 'finish' | 'drop'
): Promise<TaskRunWire | undefined> {
  return settle<TaskRunWire | undefined>(
    core().POST('/api/core/v1/tasks/runs/{id}/decide', {
      params: { path: { id } },
      body: anyBody({ decision }),
    }),
    'Failed to record the decision'
  );
}

// --- diagnostics bundle (core.diagnostics.export, F8-04a) ---------------------

/**
 * The sections of core's diagnostics bundle each export category names, keyed
 * by the ids the diagnostics page sends (AIDiagnosticsWidget's categories).
 * HEAD's server named them error_analysis, deduplication and metadata_quality
 * while the page sent errors, dedup and metadata, so on HEAD those three cards
 * never got their category's files; here each gets its sections. "general"
 * names none: every section the caller may read. The books
 * sections are internal/diagnostics/sections.go's; the core ones are what the
 * kernel always writes (system, build, health). A section the server does not
 * have fails the run, so this lists only sections that always exist.
 */
export const DIAGNOSTICS_SECTIONS_OF_CATEGORY: Readonly<Record<string, readonly string[]>> = {
  general: [],
  errors: [
    'core.system',
    'core.build',
    'core.health',
    'books.system',
    'books.library',
    'books.logs',
    'books.operations',
  ],
  dedup: [
    'core.system',
    'core.build',
    'core.health',
    'books.system',
    'books.library',
    'books.versions',
  ],
  metadata: [
    'core.system',
    'core.build',
    'core.health',
    'books.system',
    'books.library',
    'books.missing_fields',
  ],
};

/**
 * POST /api/core/v1/diagnostics: enqueues a bundle of the category's sections
 * (an unknown category is "general") and returns the run's id, which the task
 * routes read like any run.
 */
export async function startDiagnostics(
  category: string,
  failureMessage = 'Failed to start export'
): Promise<string> {
  const sections = DIAGNOSTICS_SECTIONS_OF_CATEGORY[category] ?? [];
  const body = sections.length > 0 ? { sections: [...sections] } : {};
  const answer = await settle<{ run_id?: string }>(
    core().POST('/api/core/v1/diagnostics', { body }),
    failureMessage
  );
  if (typeof answer?.run_id !== 'string' || answer.run_id === '') {
    throw new Error('Unexpected response shape from POST /api/core/v1/diagnostics');
  }
  return answer.run_id;
}

/**
 * GET /api/core/v1/diagnostics/{run}: the bundle's zip. Core serves it only to
 * the run's actor (or core:admin) on their own interactive sign-in, and leaves
 * out a section the caller's current permissions no longer satisfy.
 */
export async function downloadDiagnostics(
  run: string,
  failureMessage = 'Failed to download export'
): Promise<Blob> {
  const blob = await settle<Blob>(
    core().GET('/api/core/v1/diagnostics/{run}', { params: { path: { run } }, parseAs: 'blob' }),
    failureMessage
  );
  // Not instanceof Blob: a test environment's Blob is another realm's.
  if (!blob || typeof (blob as Blob).arrayBuffer !== 'function') {
    throw new Error(`Unexpected response from GET /api/core/v1/diagnostics/${run}`);
  }
  return blob;
}
