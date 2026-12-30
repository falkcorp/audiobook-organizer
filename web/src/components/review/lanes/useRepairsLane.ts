// file: web/src/components/review/lanes/useRepairsLane.ts
// guid: 7b1e5c28-3a94-4d6f-8e02-c5f9a1d7b340

/**
 * The repairs lane's data layer: fixers, their trials (plans), plan rows, and
 * applies.
 *
 * Shaped like the other lanes (own fetches, own AbortControllers, `active`
 * gating: an inactive lane makes no requests and polls nothing).
 *
 * ---------------------------------------------------------------------------
 * WHICH PLAN THE TABLE SHOWS
 * ---------------------------------------------------------------------------
 *
 * The server records only each fixer's NEWEST plan (`last_plan`), overwritten
 * when a trial is enqueued. So a trial that is running, or that failed, hides
 * the previous completed plan from GET /repairs. The lane therefore keeps the
 * newest COMPLETED plan it has seen per fixer (`knownPlans`) and shows that,
 * with the running or failed trial reported beside it rather than in its place.
 * Rows a reviewer was reading do not vanish because they pressed "Run trial".
 * After a reload the server's `last_completed_plan` (moved only when a plan has
 * stored all its rows) gives the same answer, so a refresh that failed or was
 * dropped by a restart does not leave the lane with no rows.
 *
 * ---------------------------------------------------------------------------
 * AFTER AN APPLY
 * ---------------------------------------------------------------------------
 *
 * A stored plan never changes, so the rows an apply wrote would stay listed. The
 * server starts a refresh plan when an apply writes (`replan_op_id`, or
 * `after_apply` on the plan ref after a reload) and the lane follows it. The
 * refresh takes minutes on a big library and does NOT block Apply: a row it still
 * lists was either written (the server refuses it as changed) or is still open.
 * Only a trial the reviewer started themselves holds Apply off (trialBlocksApply).
 * The page offset is kept across a refresh and clamped when the shorter list ends
 * before it.
 *
 * ---------------------------------------------------------------------------
 * APPLY ALWAYS WRITES, AND ASKS ONCE
 * ---------------------------------------------------------------------------
 *
 * Both apply gestures go through `dispatch`, and `dispatch` confirms, so every
 * entry point asks exactly once with the row count (the metadata lane's Replace
 * confirm, same shape). The request always carries `dry_run: false` -- see
 * startRepairApply -- because the server treats an omitted flag as a preview.
 */

import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import * as api from '../../../services/api';
import type {
  OperationV2,
  RepairApplyResult,
  RepairOpStarted,
  RepairFixer,
  RepairRow,
  RepairRowResult,
  RepairRowsFilter,
  RepairRowsPage,
} from '../../../services/api';
import type { RepairsAction } from '../reviewActions';

type Toast = (message: string, severity?: 'success' | 'error' | 'warning' | 'info') => void;

/** The server's error code for a stored plan that can only be re-run (handlers/repairs PlanNeedsRerunCode). */
const PLAN_NEEDS_RERUN_CODE = 'REPAIR_PLAN_NEEDS_RERUN';

function isPlanNeedsRerun(err: unknown): boolean {
  const e = err as { status?: number; data?: { code?: unknown } } | null;
  return e?.status === 409 && e.data?.code === PLAN_NEEDS_RERUN_CODE;
}

/**
 * Fixers the server no longer registers (owner decision 2026-11-05: their
 * trials found nothing to fix, or another fixer covers them). Stored plans,
 * applies and undo history still name them, and an old link can too; the lane
 * shows such an id labelled "retired" instead of failing. An id not listed here
 * and not served is shown as "not available".
 */
export const RETIRED_REPAIR_FIXER_IDS: ReadonlySet<string> = new Set([
  'maintenance.normalize-letter-l-ordinals',
  'maintenance.relink-stale-series',
  'dedup.split-books',
]);

/** Page sizes offered under the rows table. The server caps a page at 500. */
export const REPAIRS_PAGE_SIZES = [25, 50, 100, 250, 500] as const;
export const REPAIRS_DEFAULT_PAGE_SIZE = 50;

/** How often a running trial or apply is polled. */
export const REPAIRS_POLL_INTERVAL_MS = 1500;

/** Per-viewer conveniences only: which fixer was open, and the page size. */
export const REPAIRS_FIXER_STORAGE_KEY = 'review-repairs-fixer';
export const REPAIRS_PAGE_SIZE_STORAGE_KEY = 'review-repairs-page-size';
export const REPAIRS_SORT_STORAGE_KEY = 'review-repairs-sort';

function readStored(key: string): string | null {
  try {
    return window.localStorage.getItem(key);
  } catch {
    return null;
  }
}

function writeStored(key: string, value: string): void {
  try {
    window.localStorage.setItem(key, value);
  } catch {
    // Storage blocked (private mode, sandboxed frame): the preference is lost,
    // nothing else is.
  }
}

/**
 * A URL value as a row filter: a shape the server's rows endpoint accepts
 * (`applicable`, `skipped`, `owner_applicable`, `skipped:<kind>`, `flag:<name>`),
 * else null. Anything else would reach the server as a filter it rejects.
 */
export function parseRepairRowsFilter(raw: string | null | undefined): RepairRowsFilter | null {
  if (!raw) return null;
  if (raw === 'applicable' || raw === 'skipped' || raw === 'owner_applicable') return raw;
  // A kind or flag name is a short identifier. The server owns the list of real
  // ones, so the URL is only held to a sane shape: it must not carry arbitrary
  // text (or an unbounded amount of it) into a request.
  const named = /^(skipped|flag):(.*)$/.exec(raw);
  if (named && isRepairToken(named[2])) return raw as RepairRowsFilter;
  return null;
}

const REPAIR_TOKEN = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/;

/** An identifier-shaped value: non-empty, a plain charset, at most 64 characters. */
export function isRepairToken(raw: string | null | undefined): raw is string {
  return typeof raw === 'string' && REPAIR_TOKEN.test(raw);
}

/** A URL value as a row class, else null. */
export function parseRepairRowClass(raw: string | null | undefined): string | null {
  return isRepairToken(raw) ? raw : null;
}

/** The columns the server can sort a trial's rows by. */
export const REPAIR_SORT_KEYS = ['title', 'author', 'change', 'reason', 'risk'] as const;
export type RepairSortKey = (typeof REPAIR_SORT_KEYS)[number];
export interface RepairRowsSort {
  key: RepairSortKey;
  dir: 'asc' | 'desc';
}

/**
 * What the URL says about this lane (`?fixer=`, `?filter=`, `?class=`). Null or
 * absent fields mean "nothing said": the fixer then stays the viewer's remembered
 * one, the filter is `applicable`, the class unset.
 */
export interface RepairsUrlSeed {
  fixerId?: string | null;
  filter?: RepairRowsFilter | null;
  rowClass?: string | null;
}

function initialPageSize(): number {
  const n = Number(readStored(REPAIRS_PAGE_SIZE_STORAGE_KEY));
  return (REPAIRS_PAGE_SIZES as readonly number[]).includes(n) ? n : REPAIRS_DEFAULT_PAGE_SIZE;
}

/** The remembered sort ("reason:desc"), or null for the trial's own order. */
function initialSort(): RepairRowsSort | null {
  const [key, dir] = (readStored(REPAIRS_SORT_STORAGE_KEY) ?? '').split(':');
  const known = REPAIR_SORT_KEYS.find((k) => k === key);
  return known && (dir === 'asc' || dir === 'desc') ? { key: known, dir } : null;
}

function errorMessage(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

function isAbort(err: unknown): boolean {
  return err instanceof DOMException && err.name === 'AbortError';
}

/** Statuses of a plan that has not finished. */
function isInFlight(status: string | undefined): boolean {
  return status === 'queued' || status === 'running' || status === 'pending';
}

/** A row an apply names to the reviewer: its title and how many books it holds. */
export interface RepairApplyTarget {
  rowId: string;
  title: string;
  /** Undefined when the row's book count was never read: the count is then left out. */
  members?: number;
}

/** How many rows the confirm and the result banner list before "and N more". */
export const REPAIRS_APPLY_NAMED_ROWS = 10;

/** The target a plan row stands for: its title and member count. */
export function repairApplyTarget(r: RepairRow): RepairApplyTarget {
  return {
    rowId: r.row_id,
    title: r.title || r.row_id,
    members: r.members?.length || r.book_ids.length,
  };
}

function describeTarget(t: RepairApplyTarget): string {
  if (t.members === undefined) return `"${t.title}"`;
  return `"${t.title}" (${t.members} ${t.members === 1 ? 'book' : 'books'})`;
}

/**
 * The rows an apply names, one per line, up to REPAIRS_APPLY_NAMED_ROWS, then
 * "and N more" for the rest of `total`. Empty when no title is known.
 */
function listTargets(targets: readonly RepairApplyTarget[], total: number): string {
  const shown = targets.slice(0, REPAIRS_APPLY_NAMED_ROWS);
  if (shown.length === 0) return '';
  const lines = shown.map((t) => `  - ${describeTarget(t)}`);
  if (total > shown.length) lines.push(`  and ${(total - shown.length).toLocaleString()} more`);
  return lines.join('\n');
}

/**
 * The confirm every apply shows, whichever button sent it. Names the count,
 * lists the rows being applied (title and book count, up to ten, then "and N
 * more") when `targets` are known, and says what happens to a running scan --
 * it pauses briefly; nothing is blocked.
 */
export function repairApplyConfirmMessage(
  count: number,
  fixerTitle: string,
  targets: readonly RepairApplyTarget[] = []
): string {
  const list = listTargets(targets, count);
  return (
    `Apply ${count.toLocaleString()} repair row(s) from "${fixerTitle}"?` +
    (list ? `\n\n${list}\n\n` : ' ') +
    'This writes to the library, and each change is recorded in the book history. ' +
    'If a library scan is running it pauses briefly while the rows are written.'
  );
}

/** The result banner's naming of the rows that were applied; "" for none. */
export function summarizeAppliedRows(targets: readonly RepairApplyTarget[]): string {
  const shown = targets.slice(0, REPAIRS_APPLY_NAMED_ROWS).map(describeTarget);
  if (shown.length === 0) return '';
  const more = targets.length - shown.length;
  return `Applied: ${shown.join(', ')}${more > 0 ? `, and ${more.toLocaleString()} more` : ''}.`;
}

/** One line summarising an apply result, for the toast and the result banner. */
export function summarizeApply(r: RepairApplyResult): string {
  const parts = [
    `${r.dry_run ? 'Would apply' : 'Applied'} ${r.dry_run ? (r.by_outcome.would_apply ?? 0) : r.applied}`,
    `changed since trial ${r.changed_since_plan}`,
    `failed ${r.failed}`,
  ];
  if (r.partially_applied > 0) parts.push(`partly applied ${r.partially_applied}`);
  const retry = r.retry_later ?? r.by_outcome.retry_later ?? 0;
  if (retry > 0) parts.push(`retry later ${retry}`);
  const guarded = r.by_outcome.skipped_guard ?? 0;
  if (guarded > 0) parts.push(`skipped by guard ${guarded}`);
  const ownerRefused = r.by_outcome.owner_apply_refused ?? 0;
  if (ownerRefused > 0) parts.push(`owner apply refused ${ownerRefused}`);
  const canceled = r.by_outcome.canceled_skipped ?? 0;
  if (canceled > 0) parts.push(`canceled before finishing ${canceled}`);
  if (r.not_in_plan && r.not_in_plan.length > 0) parts.push(`not in trial ${r.not_in_plan.length}`);
  let line = parts.join(' · ');
  if (r.dry_run) line = `Preview only, nothing was written: ${line}`;
  if (r.aborted) line += ` · stopped early: ${r.aborted}`;
  return line;
}

/**
 * The severity of an apply result, for the toast and the result banner alike:
 * warning when anything was not written (failed, partly applied, retry later,
 * owner apply refused, canceled before the row, stopped early) or when it was
 * only a preview. A canceled apply does not set `aborted` (that is the lost
 * stand-down lease), so canceled_skipped is checked on its own.
 */
export function applySeverity(r: RepairApplyResult): 'success' | 'warning' {
  return r.failed > 0 ||
    r.partially_applied > 0 ||
    (r.retry_later ?? 0) > 0 ||
    (r.by_outcome.owner_apply_refused ?? 0) > 0 ||
    (r.by_outcome.canceled_skipped ?? 0) > 0 ||
    r.aborted ||
    r.dry_run
    ? 'warning'
    : 'success';
}

/**
 * The owner-apply confirm: names the book and quotes the row's own
 * `owner_apply_reason` (what this one click writes, in the fixer's words), then
 * says plainly that only database rows change and that the change is recorded
 * under the owner's name and can be reverted. Fixer-agnostic: the reason is
 * the fixer's, so this works for every fixer that marks owner rows.
 */
export function repairOwnerApplyConfirmMessage(
  title: string,
  fixerTitle: string,
  reason: string
): string {
  const why = reason.trim();
  return (
    `Apply "${title}" from "${fixerTitle}" as the owner?` +
    (why ? ` ${why}${/[.!?]$/.test(why) ? '' : '.'}` : '') +
    ' Only database rows change: no file is moved or written. ' +
    "The change is recorded in the operation's history under your name and can be " +
    'reverted from the operation.'
  );
}

/** The newest completed plan the lane has seen for a fixer. */
interface KnownPlan {
  opId: string;
  completedAt: string;
}

/**
 * Records `plan` unless the lane already holds a NEWER completed plan for the
 * fixer. A fixer list fetched before a trial finished (or one whose last-run
 * pointer the server failed to record) must not take the table back to an
 * older plan.
 */
function withNewerPlan(
  prev: Record<string, KnownPlan>,
  fixerId: string,
  plan: KnownPlan
): Record<string, KnownPlan> {
  const cur = prev[fixerId];
  if (cur?.opId === plan.opId) return prev;
  if (cur && Date.parse(cur.completedAt) > Date.parse(plan.completedAt)) return prev;
  return { ...prev, [fixerId]: plan };
}

/**
 * Outcomes after which a row is not re-sent from the same plan: it was written
 * (in full or in part), or the server refused it as changed or not applicable
 * and will again until a new trial. Failed, aborted, retry-later and
 * guard-skipped rows stay selectable: a retry can succeed.
 */
export const SETTLED_OUTCOMES: ReadonlySet<string> = new Set([
  'applied',
  'partially_applied',
  'changed_since_plan',
  'not_applicable',
]);

export interface RepairApplyProblem {
  severity: 'error' | 'warning';
  message: string;
}

/** A trial the lane is following (or that ended without a usable plan). */
export interface RepairTrialState {
  opId: string;
  phase: 'running' | 'failed';
  message?: string;
  /**
   * The server started this trial itself when an apply finished, to drop the rows
   * the apply wrote (repairs.apply's `replan_op_id`). The panel says so while it
   * runs: the rows on screen are from before the apply.
   */
  afterApply?: boolean;
}

/**
 * Whether a running trial holds Apply off. A trial the reviewer started does: its
 * rows are about to replace the ones on screen. The refresh the server starts
 * after an apply does not: it exists because of the reviewer's own apply, takes
 * minutes on a large library, and an apply from the old rows is checked row by
 * row against the library anyway.
 */
export function trialBlocksApply(trial: RepairTrialState | null | undefined): boolean {
  return trial?.phase === 'running' && !trial.afterApply;
}

export interface RepairsLane {
  active: boolean;

  /** The fixer whose params form is open (`input_form`), if any. */
  inputFormFixerId: string | null;
  closeInputForm: () => void;

  fixers: RepairFixer[];
  fixersLoading: boolean;
  /** GET /repairs failed. Distinct from an empty list (no fixers registered). */
  fixersError: string | null;
  /**
   * A fixer id a link asked for (?fixer=) that the server does not list: one
   * retired since the link was made, or a typo. The lane opens the first fixer
   * instead and shows this id, labelled retired when it is one, until the
   * reviewer picks a fixer. Null otherwise.
   */
  unlistedFixerId: string | null;
  reloadFixers: () => void;
  /**
   * Whether this sign-in may apply owner rows (GET /repairs/owner-status), or
   * null while unknown / when the read failed (the server still decides).
   */
  ownerStatus: api.RepairOwnerStatus | null;

  selectedFixerId: string | null;
  /**
   * What the address bar should say for `?fixer=`: the selected fixer, or, while a
   * fixer from the URL is waiting for the list to load, that fixer. Without the
   * second half the mirror reads `selectedFixerId` (null until the list arrives)
   * and erases the link's own parameter.
   */
  urlFixerId: string | null;
  selectedFixer: RepairFixer | null;
  selectFixer: (id: string) => void;

  /** The completed plan whose rows are shown, or null when there is none yet. */
  planOpId: string | null;
  /** The selected fixer's running or failed trial, if any. */
  trial: RepairTrialState | null;
  /** Trials by fixer id, for the rail. */
  trials: Record<string, RepairTrialState>;

  filter: RepairRowsFilter;
  setFilter: (f: RepairRowsFilter) => void;
  /** Row class the page is narrowed to (fixers that classify rows), or null. */
  rowClass: string | null;
  setRowClass: (c: string | null) => void;
  /** Move the lane to what a new URL says; see the hook. */
  applyUrlSeed: (seed: RepairsUrlSeed) => void;
  /** Order of the whole list, not just the page; null is the trial's own order. */
  sort: RepairRowsSort | null;
  setSort: (s: RepairRowsSort | null) => void;
  offset: number;
  pageSize: number;
  setOffset: (offset: number) => void;
  setPageSize: (n: number) => void;

  /** The loaded page, only when it belongs to the plan and filter on screen. */
  page: RepairRowsPage | null;
  rows: RepairRow[];
  rowsLoading: boolean;
  rowsError: string | null;
  /**
   * The rows error is the server saying the stored plan cannot be read any
   * more (an old-format plan, or rows that do not match its summary) and that
   * only running the plan again helps: the panel offers "Run plan again", not
   * a Retry that would read the same plan.
   */
  rowsNeedRerun: boolean;
  /**
   * The server refused the rows with 403: the caller lacks a permission the
   * fixer requires (plan rows carry other people's data). The panel says so
   * and offers no Retry, which would be refused the same way.
   */
  rowsForbidden: boolean;
  reloadRows: () => void;

  selectedRowIds: ReadonlySet<string>;
  toggleRow: (rowId: string) => void;
  /** Selects every applicable row on the loaded page. */
  selectPage: () => void;
  /**
   * Ticks (`on`) or unticks the given rows, leaving every other row as it is.
   * Skipped and already-settled rows are never ticked.
   */
  selectRows: (rowIds: readonly string[], on: boolean) => void;
  clearSelection: () => void;

  /** An apply is in flight for the selected fixer. */
  applying: boolean;
  /** Apply-all is reading the rows its confirm names; the buttons stay off. */
  applyPreparing: boolean;
  /** The last apply went wrong (error) or out of sight (warning). */
  applyError: RepairApplyProblem | null;
  /** Rows of the plan on screen that an apply already settled; not re-sent. */
  settledRowIds: ReadonlySet<string>;
  /** The plan's applicable count less the settled rows (null: no page yet). */
  remainingApplicable: number | null;
  /**
   * The selected fixer's latest apply result, for the banner. It outlives the
   * refresh the apply started (the refreshed plan is its `replan_op_id`), and goes
   * away when dismissed, or when another trial or apply starts.
   */
  applyResult: RepairApplyResult | null;
  /** Hides the selected fixer's apply result banner. */
  dismissApplyResult: () => void;
  /** The rows that apply wrote (outcome "applied"), titles for the banner. */
  appliedRows: readonly RepairApplyTarget[];
  /** Every outcome reported for the plan on screen, across applies. */
  rowOutcomes: ReadonlyMap<string, RepairRowResult>;

  dispatch: (action: RepairsAction) => void;
}

/**
 * `seed` is what the URL says (see RepairsUrlSeed), read on the first render. The
 * workspace mirrors the lane's choices back to the URL; none of that reaches the
 * per-viewer storage key (only a reviewer's own click does that). `seed.fixerId`
 * is `?fixer=<id>`. It is held in a ref, not put into
 * the selection, and applied once when the fixer list first loads, and only if
 * the server lists that id; an unknown id is ignored, leaving the viewer's
 * remembered fixer (or the first one listed).
 */
export function useRepairsLane(
  toast: Toast,
  active = true,
  seed: RepairsUrlSeed = {}
): RepairsLane {
  const seedFixerId = seed.fixerId ?? null;
  const [fixers, setFixers] = useState<RepairFixer[]>([]);
  // True once a load has SUCCEEDED, even with an empty list. `fixers.length === 0`
  // cannot stand in for it: a list that loaded empty will not be fetched again,
  // so a seed parked on it would never be consumed.
  const [fixersLoaded, setFixersLoaded] = useState(false);
  const [fixersLoading, setFixersLoading] = useState(false);
  const [fixersError, setFixersError] = useState<string | null>(null);
  const [unlistedFixerId, setUnlistedFixerId] = useState<string | null>(null);
  const [fixersNonce, setFixersNonce] = useState(0);
  const [ownerStatus, setOwnerStatus] = useState<api.RepairOwnerStatus | null>(null);

  const [selectedFixerId, setSelectedFixerId] = useState<string | null>(() =>
    readStored(REPAIRS_FIXER_STORAGE_KEY)
  );
  // The URL's `?fixer=`, consumed by the first successful fixer-list load. Held in
  // a ref for the load's callback AND in state, so the address bar can keep
  // saying `fixer=X` while the list is still loading (see `urlFixerId`).
  const fixerSeedRef = useRef<string | null>(seedFixerId);
  const [parkedFixerId, setParkedFixerId] = useState<string | null>(seedFixerId);
  const parkFixerSeed = useCallback((id: string | null) => {
    fixerSeedRef.current = id;
    setParkedFixerId(id);
  }, []);
  const [knownPlans, setKnownPlans] = useState<Record<string, KnownPlan>>({});
  const [trials, setTrials] = useState<Record<string, RepairTrialState>>({});
  // Plans the server started to refresh a trial after an apply. State, because
  // the render-phase view reset below reads it; the ref mirrors it for the polls.
  const [refreshPlanIds, setRefreshPlanIds] = useState<ReadonlySet<string>>(() => new Set());
  const refreshOpsRef = useRef(new Set<string>());
  const markRefreshPlans = useCallback((ids: readonly string[]) => {
    const fresh = ids.filter((id) => !refreshOpsRef.current.has(id));
    if (fresh.length === 0) return;
    for (const id of fresh) refreshOpsRef.current.add(id);
    setRefreshPlanIds((prev) => new Set([...prev, ...fresh]));
  }, []);
  // The newest trial the lane follows per fixer, so a trial that finishes after a
  // newer one was started does not announce itself as the answer.
  const latestTrialRef = useRef<Record<string, string>>({});
  // followTrial runs from long-lived closures (an apply that finishes minutes
  // after it started): it reads the current `active`, not the one it was made with.
  const activeRef = useRef(active);
  useEffect(() => {
    activeRef.current = active;
  }, [active]);

  const [filter, setFilterState] = useState<RepairRowsFilter>(seed.filter ?? 'applicable');
  const [rowClass, setRowClassState] = useState<string | null>(seed.rowClass ?? null);
  const [offset, setOffset] = useState(0);
  const [pageSize, setPageSizeState] = useState<number>(initialPageSize);
  const [sort, setSortState] = useState<RepairRowsSort | null>(initialSort);
  const [page, setPage] = useState<RepairRowsPage | null>(null);
  const [rowsLoading, setRowsLoading] = useState(false);
  const [rowsError, setRowsError] = useState<string | null>(null);
  const [rowsNeedRerun, setRowsNeedRerun] = useState(false);
  const [rowsForbidden, setRowsForbidden] = useState(false);
  const [rowsNonce, setRowsNonce] = useState(0);

  const [selectedRowIds, setSelectedRowIds] = useState<Set<string>>(() => new Set());
  const [applyingFor, setApplyingFor] = useState<string | null>(null);
  // Apply-all reads its first rows before it asks for the confirm. While that
  // read is in flight the buttons stay disabled and a second click is
  // ignored, so one click never opens two confirms. The ref is the guard
  // (state is not yet visible to a second click in the same tick); the state
  // is what the buttons render.
  const preparingApplyRef = useRef(false);
  const [preparingApplyFor, setPreparingApplyFor] = useState<string | null>(null);
  const [applyErrors, setApplyErrors] = useState<Record<string, RepairApplyProblem>>({});
  const [applyResults, setApplyResults] = useState<Record<string, RepairApplyResult>>({});
  // The rows each fixer's latest apply wrote (outcome "applied"), for the
  // result banner to name.
  const [appliedTargets, setAppliedTargets] = useState<
    Record<string, readonly RepairApplyTarget[]>
  >({});
  // Every row outcome reported for a plan, merged across applies, so a second
  // apply does not wipe the first one's badges.
  const [outcomesByPlan, setOutcomesByPlan] = useState<
    Record<string, Record<string, RepairRowResult>>
  >({});

  const selectedFixer = useMemo(
    () => fixers.find((f) => f.id === selectedFixerId) ?? null,
    [fixers, selectedFixerId]
  );
  const planOpId = selectedFixerId ? (knownPlans[selectedFixerId]?.opId ?? null) : null;

  // Offset and selection belong to one plan of one fixer. Reset them during
  // render when that changes (React's derived-state pattern), not in an effect:
  // an effect would let the rows fetch fire once at the stale offset first.
  //
  // One exception: the same fixer's plan changing to the refresh an apply started.
  // That is the same list minus the rows the apply wrote, so the reviewer stays on
  // their page (the rows effect clamps the offset if the list now ends before it)
  // and keeps their ticks, less the rows the apply settled, which are leaving it.
  const [seenView, setSeenView] = useState({ fixerId: selectedFixerId, planOpId });
  if (seenView.fixerId !== selectedFixerId || seenView.planOpId !== planOpId) {
    setSeenView({ fixerId: selectedFixerId, planOpId });
    const previous = seenView.planOpId;
    const refreshed =
      seenView.fixerId === selectedFixerId &&
      previous !== null &&
      planOpId !== null &&
      refreshPlanIds.has(planOpId);
    if (refreshed) {
      const written = outcomesByPlan[previous] ?? {};
      setSelectedRowIds((prev) => {
        const next = new Set<string>();
        for (const id of prev) {
          const o = written[id];
          if (!o || !SETTLED_OUTCOMES.has(o.outcome)) next.add(id);
        }
        return next;
      });
    } else {
      setOffset(0);
      setSelectedRowIds(new Set());
    }
  }

  // ---- fixer list ---------------------------------------------------------
  useEffect(() => {
    if (!active) return;
    const ctrl = new AbortController();
    setFixersLoading(true);
    setFixersError(null);
    api
      .listRepairFixers({ signal: ctrl.signal })
      .then((list) => {
        if (ctrl.signal.aborted) return;
        setFixers(list);
        setFixersLoaded(true);
        // A refresh the server started is named on its plan ref, so a lane that
        // reloads after one finished knows to keep the reviewer's page.
        markRefreshPlans(
          list.flatMap((f) =>
            [f.last_plan, f.last_completed_plan].flatMap((r) => (r?.after_apply ? [r.operation_id] : []))
          )
        );
        setKnownPlans((prev) => {
          let next = prev;
          for (const f of list) {
            // last_completed_plan is the newest plan that stored all its rows;
            // last_plan is the newest enqueued and counts only once completed.
            for (const ref of [f.last_completed_plan, f.last_plan]) {
              if (ref?.status !== 'completed') continue;
              next = withNewerPlan(next, f.id, {
                opId: ref.operation_id,
                completedAt: ref.completed_at ?? ref.queued_at,
              });
            }
          }
          return next;
        });
        // A trial the lane was following that the server now reports as done
        // (followed poll aborted when the lane went inactive, say).
        setTrials((prev) => {
          let changed = false;
          const next = { ...prev };
          for (const f of list) {
            const t = next[f.id];
            const done =
              t !== undefined &&
              [f.last_plan, f.last_completed_plan].some(
                (r) => r?.operation_id === t.opId && r.status === 'completed'
              );
            if (done) {
              delete next[f.id];
              changed = true;
            }
          }
          return changed ? next : prev;
        });
        const seed = fixerSeedRef.current;
        parkFixerSeed(null);
        const seeded = seed && list.some((f) => f.id === seed) ? seed : null;
        setUnlistedFixerId(seed && !seeded ? seed : null);
        setSelectedFixerId((cur) =>
          seeded ?? (cur && list.some((f) => f.id === cur) ? cur : (list[0]?.id ?? null))
        );
      })
      .catch((err: unknown) => {
        if (ctrl.signal.aborted) return;
        const status = (err as { status?: number } | null)?.status;
        setFixersError(
          status === 404
            ? 'This server has no repairs endpoints yet. It needs a build that includes the repairs framework.'
            : errorMessage(err, 'Failed to load the repair fixers.')
        );
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setFixersLoading(false);
      });
    return () => ctrl.abort();
  }, [active, fixersNonce, parkFixerSeed, markRefreshPlans]);

  // ---- owner status ------------------------------------------------------
  // Read with the fixer list. A failure leaves it unknown: the button stays,
  // and the server's 403 names the reason if it refuses.
  useEffect(() => {
    if (!active) return;
    const ctrl = new AbortController();
    Promise.resolve(api.getRepairOwnerStatus?.({ signal: ctrl.signal }))
      .then((st) => {
        if (!ctrl.signal.aborted) setOwnerStatus(st ?? null);
      })
      .catch(() => {
        if (!ctrl.signal.aborted) setOwnerStatus(null);
      });
    return () => ctrl.abort();
  }, [active, fixersNonce]);

  const reloadFixers = useCallback(() => setFixersNonce((n) => n + 1), []);

  // ---- following trials ---------------------------------------------------
  const trialPolls = useRef(new Map<string, AbortController>());

  const followTrial = useCallback(
    (fixerId: string, opId: string, afterApply = false) => {
      // An inactive lane makes no requests. The next fixer load (on activation)
      // re-follows a plan the server reports as still running.
      if (!activeRef.current) return;
      if (afterApply) markRefreshPlans([opId]);
      if (trialPolls.current.has(opId)) {
        // Already followed (the fixer list saw it in flight first): only say why
        // it runs, so the panel names the refresh.
        if (afterApply) {
          setTrials((prev) =>
            prev[fixerId]?.opId === opId ? { ...prev, [fixerId]: { ...prev[fixerId], afterApply } } : prev
          );
        }
        return;
      }
      const ctrl = new AbortController();
      trialPolls.current.set(opId, ctrl);
      latestTrialRef.current[fixerId] = opId;
      // Whether this plan is a refresh is read when the poll ends, not captured:
      // the fixer list can name it before the apply result does.
      const isRefresh = () => refreshOpsRef.current.has(opId);
      setTrials((prev) => ({ ...prev, [fixerId]: { opId, phase: 'running', ...(afterApply && { afterApply }) } }));
      api
        .pollOperationV2(opId, undefined, REPAIRS_POLL_INTERVAL_MS, {
          signal: ctrl.signal,
          requestTimeoutMs: api.REPAIRS_FETCH_TIMEOUT_MS,
        })
        .then((op) => {
          if (ctrl.signal.aborted) return;
          if (op.status === 'completed') {
            setKnownPlans((prev) =>
              withNewerPlan(prev, fixerId, {
                opId,
                completedAt: op.completed_at ?? new Date().toISOString(),
              })
            );
            setTrials((prev) => {
              if (prev[fixerId]?.opId !== opId) return prev;
              const next = { ...prev };
              delete next[fixerId];
              return next;
            });
            // A newer trial of this fixer is being followed (a second apply's
            // refresh): its banner and its own completion speak for the fixer.
            if (latestTrialRef.current[fixerId] === opId) {
              toast(
                isRefresh()
                  ? 'Trial refreshed after the apply. The rows it wrote are no longer listed.'
                  : 'Trial finished. Its rows are ready to review.',
                'success'
              );
            }
            setFixersNonce((n) => n + 1);
          } else {
            const message = op.error_message || `The trial ended with status "${op.status}".`;
            // Only the trial the lane still follows is shown as failed: an older
            // one ending late must not replace the state of a newer one.
            setTrials((prev) =>
              prev[fixerId]?.opId === opId
                ? { ...prev, [fixerId]: { opId, phase: 'failed', message, ...(isRefresh() && { afterApply: true }) } }
                : prev
            );
            toast(`Trial failed: ${message}`, 'error');
          }
        })
        .catch((err: unknown) => {
          if (ctrl.signal.aborted || isAbort(err)) {
            // The lane went inactive or unmounted. Forget the running state;
            // the next fixer load re-follows the trial if it is still going.
            setTrials((prev) => {
              if (prev[fixerId]?.opId !== opId) return prev;
              const next = { ...prev };
              delete next[fixerId];
              return next;
            });
            return;
          }
          const message = `Lost track of the trial: ${errorMessage(err, 'unknown error')}`;
          setTrials((prev) =>
            prev[fixerId]?.opId === opId
              ? { ...prev, [fixerId]: { opId, phase: 'failed', message, ...(isRefresh() && { afterApply: true }) } }
              : prev
          );
          // If it is still running, the reload's auto-follow picks it back up.
          setFixersNonce((n) => n + 1);
        })
        .finally(() => {
          if (trialPolls.current.get(opId) === ctrl) trialPolls.current.delete(opId);
        });
    },
    [markRefreshPlans, toast]
  );

  // Follow any trial the server reports as still running -- one started from
  // another tab, or before a reload -- so it does not look idle.
  useEffect(() => {
    if (!active) return;
    for (const f of fixers) {
      const lp = f.last_plan;
      if (lp && isInFlight(lp.status)) followTrial(f.id, lp.operation_id, lp.after_apply === true);
    }
  }, [active, fixers, followTrial]);

  // An inactive lane polls nothing.
  useEffect(() => {
    if (active) return;
    const polls = trialPolls.current;
    for (const ctrl of polls.values()) ctrl.abort();
    polls.clear();
  }, [active]);

  const applyPolls = useRef(new Set<AbortController>());
  useEffect(() => {
    const trialsMap = trialPolls.current;
    const applies = applyPolls.current;
    return () => {
      for (const ctrl of trialsMap.values()) ctrl.abort();
      trialsMap.clear();
      for (const ctrl of applies) ctrl.abort();
      applies.clear();
    };
  }, []);

  // The class of every row this session has read, keyed "<plan>|<row id>":
  // settled outcomes carry no class, and under a selected class the "apply
  // all" count subtracts only that class's settled rows. Every settled row
  // was read first (a page on screen, or collectApplicableIds), so it is here.
  const [rowClasses, setRowClasses] = useState<Readonly<Record<string, string>>>({});
  // The title and book count of every row read, same key: the apply confirm
  // and the result banner name rows, and a selection can span pages.
  const rowTargets = useRef(new Map<string, RepairApplyTarget>());
  const noteRowClasses = useCallback((plan: string, rows: readonly RepairRow[]) => {
    for (const r of rows) rowTargets.current.set(`${plan}|${r.row_id}`, repairApplyTarget(r));
    setRowClasses((prev) => {
      let next: Record<string, string> | null = null;
      for (const r of rows) {
        const key = `${plan}|${r.row_id}`;
        if (r.class && prev[key] !== r.class) {
          next ??= { ...prev };
          next[key] = r.class;
        }
      }
      return next ?? prev;
    });
  }, []);

  // ---- rows ---------------------------------------------------------------
  useEffect(() => {
    if (!active || !selectedFixerId || !planOpId) return;
    const ctrl = new AbortController();
    setRowsLoading(true);
    setRowsError(null);
    setRowsNeedRerun(false);
    api
      .getRepairPlanRows(
        selectedFixerId,
        planOpId,
        { filter, offset, limit: pageSize, rowClass: rowClass ?? undefined, ...(sort ? { sort } : {}) },
        { signal: ctrl.signal }
      )
      .then((p) => {
        if (ctrl.signal.aborted) return;
        // The list ends before the page the reviewer was on (a refresh dropped the
        // rows an apply wrote): move to the last page that has rows, or the first.
        // Without this they would see an empty page of a list that is not empty.
        if (offset > 0 && p.rows.length === 0 && offset >= p.total) {
          setOffset(p.total > 0 ? Math.floor((p.total - 1) / pageSize) * pageSize : 0);
          return;
        }
        noteRowClasses(p.plan_op_id, p.rows);
        setPage(p);
      })
      .catch((err: unknown) => {
        if (ctrl.signal.aborted) return;
        setPage(null);
        setRowsError(errorMessage(err, 'Failed to load the trial rows.'));
        setRowsNeedRerun(isPlanNeedsRerun(err));
        setRowsForbidden((err as { status?: number } | null)?.status === 403);
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setRowsLoading(false);
      });
    return () => ctrl.abort();
  }, [active, selectedFixerId, planOpId, filter, rowClass, sort, offset, pageSize, rowsNonce, noteRowClasses]);

  const reloadRows = useCallback(() => setRowsNonce((n) => n + 1), []);

  // The loaded page counts only when it is the page on screen: a response for
  // the previous fixer, plan or filter must not render under the new one.
  const currentPage =
    page &&
    page.fixer_id === selectedFixerId &&
    page.plan_op_id === planOpId &&
    (page.filter ?? '') === filter &&
    (page.class ?? '') === (rowClass ?? '')
      ? page
      : null;
  const rows = useMemo(() => currentPage?.rows ?? [], [currentPage]);

  // ---- selection ----------------------------------------------------------
  const toggleRow = useCallback((rowId: string) => {
    setSelectedRowIds((prev) => {
      const next = new Set(prev);
      if (next.has(rowId)) next.delete(rowId);
      else next.add(rowId);
      return next;
    });
  }, []);

  const planOutcomes = useMemo(
    () => (planOpId ? (outcomesByPlan[planOpId] ?? {}) : {}),
    [outcomesByPlan, planOpId]
  );
  const settledRowIds = useMemo(() => {
    const set = new Set<string>();
    for (const r of Object.values(planOutcomes)) {
      if (SETTLED_OUTCOMES.has(r.outcome)) set.add(r.row_id);
    }
    return set;
  }, [planOutcomes]);

  const selectPage = useCallback(() => {
    setSelectedRowIds((prev) => {
      const next = new Set(prev);
      for (const r of rows) if (!r.skipped && !settledRowIds.has(r.row_id)) next.add(r.row_id);
      return next;
    });
  }, [rows, settledRowIds]);

  const selectRows = useCallback(
    (rowIds: readonly string[], on: boolean) => {
      const skipped = new Set(rows.filter((r) => r.skipped).map((r) => r.row_id));
      setSelectedRowIds((prev) => {
        const next = new Set(prev);
        for (const id of rowIds) {
          if (!on) next.delete(id);
          else if (!skipped.has(id) && !settledRowIds.has(id)) next.add(id);
        }
        return next;
      });
    },
    [rows, settledRowIds]
  );

  const clearSelection = useCallback(() => setSelectedRowIds(new Set()), []);

  const setFilter = useCallback((f: RepairRowsFilter) => {
    setFilterState(f);
    setOffset(0);
  }, []);

  const setRowClass = useCallback((c: string | null) => {
    setRowClassState(c);
    setOffset(0);
  }, []);

  const setPageSize = useCallback((n: number) => {
    setPageSizeState(n);
    setOffset(0);
    writeStored(REPAIRS_PAGE_SIZE_STORAGE_KEY, String(n));
  }, []);

  const setSort = useCallback((s: RepairRowsSort | null) => {
    setSortState(s);
    setOffset(0);
    writeStored(REPAIRS_SORT_STORAGE_KEY, s ? `${s.key}:${s.dir}` : '');
  }, []);

  const selectFixer = useCallback((id: string) => {
    setUnlistedFixerId(null);
    setSelectedFixerId(id);
    setFilterState('applicable');
    setRowClassState(null);
    writeStored(REPAIRS_FIXER_STORAGE_KEY, id);
  }, []);

  // A URL change that arrives while the lane is mounted (a link, back/forward).
  // Same landing as the first load gives the seed: an unknown fixer is ignored,
  // a fixer the list has not loaded yet waits for it. Once a load has succeeded
  // nothing is parked: a fixer the list does not hold would sit in the address
  // bar forever with nothing on screen to match it. Never writes the viewer's
  // storage key; that is for the reviewer's own click.
  const applyUrlSeed = useCallback(
    (next: RepairsUrlSeed) => {
      const id = next.fixerId ?? null;
      if (id) {
        if (!fixersLoaded) parkFixerSeed(id);
        else if (fixers.some((f) => f.id === id)) {
          setUnlistedFixerId(null);
          setSelectedFixerId(id);
        } else setUnlistedFixerId(id);
      }
      setFilterState(next.filter ?? 'applicable');
      setRowClassState(next.rowClass ?? null);
      setOffset(0);
    },
    [fixers, fixersLoaded, parkFixerSeed]
  );

  // ---- actions ------------------------------------------------------------
  const clearApplyResult = useCallback((fixerId: string) => {
    setApplyResults((prev) => {
      if (!(fixerId in prev)) return prev;
      const next = { ...prev };
      delete next[fixerId];
      return next;
    });
  }, []);

  const [inputFormFixerId, setInputFormFixerId] = useState<string | null>(null);
  const closeInputForm = useCallback(() => setInputFormFixerId(null), []);

  const runTrial = useCallback(
    async (fixerId: string, params?: Record<string, unknown>) => {
      // A fixer whose plan needs params only the API takes cannot be started
      // from here: the lane sends none, so the trial could only fail. The rail
      // and the header offer no live control for it; a stray dispatch (a
      // shortcut, a stale click) is refused here with the reason, before the
      // previous apply's banner is cleared.
      const fixer = fixers.find((f) => f.id === fixerId);
      if (fixer?.api_only_reason) {
        toast(`This repair cannot be started from here. ${fixer.api_only_reason}`, 'info');
        return;
      }
      // Its plan needs params: the form collects them and dispatches again.
      if (fixer?.input_form && !params) {
        setInputFormFixerId(fixerId);
        return;
      }
      setInputFormFixerId(null);
      // Starting another trial ends the previous apply's banner.
      clearApplyResult(fixerId);
      try {
        const started = await (params ? api.startRepairPlan(fixerId, params) : api.startRepairPlan(fixerId));
        if (started.deduped) {
          toast('A trial with the same settings is already running; following it.', 'info');
        } else {
          toast('Trial started. Nothing is written until you apply rows from it.', 'info');
        }
        followTrial(fixerId, started.operation_id);
      } catch (err) {
        toast(`Could not start the trial: ${errorMessage(err, 'unknown error')}`, 'error');
      }
    },
    [clearApplyResult, fixers, followTrial, toast]
  );

  /**
   * Every applicable row id of the stored plan (of rowClass only, when set),
   * less the rows already settled.
   */
  const collectApplicableIds = useCallback(
    async (fixerId: string, plan: string, settled: ReadonlySet<string>, rowClass?: string): Promise<string[]> => {
      const ids: string[] = [];
      for (let off = 0; ; ) {
        const p = await api.getRepairPlanRows(fixerId, plan, {
          filter: 'applicable',
          offset: off,
          limit: api.REPAIRS_ROWS_MAX_LIMIT,
          rowClass,
        });
        noteRowClasses(plan, p.rows);
        for (const r of p.rows) if (!r.skipped && !settled.has(r.row_id)) ids.push(r.row_id);
        off += p.rows.length;
        if (p.rows.length === 0 || off >= p.total) return ids;
      }
    },
    [noteRowClasses]
  );

  const runApply = useCallback(
    async (
      fixerId: string,
      plan: string,
      resolveIds: () => Promise<string[]>,
      start: (fixerId: string, plan: string, rowIds: string[]) => Promise<RepairOpStarted> = api.startRepairApply
    ) => {
      const ctrl = new AbortController();
      applyPolls.current.add(ctrl);
      setApplyingFor(fixerId);
      // Starting another apply ends the previous one's banner.
      clearApplyResult(fixerId);
      setApplyErrors((prev) => {
        const next = { ...prev };
        delete next[fixerId];
        return next;
      });
      const report = (problem: RepairApplyProblem) => {
        setApplyErrors((prev) => ({ ...prev, [fixerId]: problem }));
        toast(problem.message, problem.severity);
      };
      try {
        // 1. Start. A failure here means nothing was enqueued.
        let started: RepairOpStarted;
        try {
          const rowIds = await resolveIds();
          if (rowIds.length === 0) {
            toast('No rows left to apply from this trial.', 'info');
            return;
          }
          started = await start(fixerId, plan, rowIds);
        } catch (err) {
          report({
            severity: 'error',
            message: `Apply not started: ${errorMessage(err, 'unknown error')}`,
          });
          return;
        }

        // 2. Follow. From here the op exists on the server and may be
        // writing, so losing sight of it is NOT a failed apply: saying so
        // would invite a second apply of the same rows.
        let op: OperationV2;
        try {
          op = await api.pollOperationV2(started.operation_id, undefined, REPAIRS_POLL_INTERVAL_MS, {
            signal: ctrl.signal,
            requestTimeoutMs: api.REPAIRS_FETCH_TIMEOUT_MS,
          });
        } catch (err) {
          if (ctrl.signal.aborted || isAbort(err)) return;
          report({
            severity: 'warning',
            message:
              `Lost track of apply ${started.operation_id} (${errorMessage(err, 'unknown error')}); ` +
              'it may still be writing. Check the operations list before applying again.',
          });
          setFixersNonce((n) => n + 1);
          return;
        }

        // 3. Read the result. A failed op may have stored none; its own error
        // then says why. A completed op whose result cannot be read DID run:
        // report that, not a failure.
        let result: RepairApplyResult | null = null;
        try {
          result = await api.getRepairApplyResult(started.operation_id);
        } catch (err) {
          if (op.status === 'completed') {
            report({
              severity: 'warning',
              message:
                `Apply ${started.operation_id} finished, but its result could not be read ` +
                `(${errorMessage(err, 'unknown error')}). Re-run the trial to see what changed.`,
            });
            setFixersNonce((n) => n + 1);
            return;
          }
        }
        if (!result) {
          report({
            severity: 'error',
            message: `Apply failed: ${op.error_message || `the operation ended with status "${op.status}".`}`,
          });
          setFixersNonce((n) => n + 1);
          return;
        }
        const r = result;
        setApplyResults((prev) => ({ ...prev, [fixerId]: r }));
        setAppliedTargets((prev) => ({
          ...prev,
          [fixerId]: r.rows
            .filter((row) => row.outcome === 'applied')
            .map(
              (row) =>
                rowTargets.current.get(`${r.plan_op_id}|${row.row_id}`) ?? {
                  rowId: row.row_id,
                  title: row.row_id,
                }
            ),
        }));
        setOutcomesByPlan((prev) => {
          const merged = { ...(prev[r.plan_op_id] ?? {}) };
          for (const row of r.rows) merged[row.row_id] = row;
          return { ...prev, [r.plan_op_id]: merged };
        });
        setSelectedRowIds(new Set());
        toast(summarizeApply(r), applySeverity(r));
        // The stored trial never changes, so the rows this apply wrote would stay
        // listed. The server started a fresh trial when it wrote (replan_op_id):
        // follow it, and the rows switch to its plan -- and refetch -- when it
        // completes. No id and an error: say so, the owner re-runs the trial.
        if (r.replan_op_id) {
          followTrial(fixerId, r.replan_op_id, true);
        } else if (r.replan_error) {
          toast(
            `The trial could not be refreshed automatically (${r.replan_error}). Run the trial again to drop the applied rows.`,
            'warning'
          );
        }
        setFixersNonce((n) => n + 1);
      } finally {
        applyPolls.current.delete(ctrl);
        if (!ctrl.signal.aborted) setApplyingFor((cur) => (cur === fixerId ? null : cur));
      }
    },
    [clearApplyResult, followTrial, toast]
  );

  const fixerTitle = useCallback(
    (id: string) => fixers.find((f) => f.id === id)?.title ?? id,
    [fixers]
  );

  // Rows of this plan still worth sending. The stored plan never changes, so
  // without the subtraction a second "apply all" would re-send rows already
  // applied and the server would report them as changed since the trial.
  // Under a selected class it counts that class's rows only, the rows "apply
  // all" then sends.
  const remainingApplicable = useMemo(() => {
    if (currentPage === null) return null;
    if (!rowClass) return Math.max(0, currentPage.applicable - settledRowIds.size);
    let settledInClass = 0;
    for (const id of settledRowIds) if (rowClasses[`${planOpId}|${id}`] === rowClass) settledInClass++;
    return Math.max(0, (currentPage.applicable_in_class ?? 0) - settledInClass);
  }, [currentPage, rowClass, settledRowIds, planOpId, rowClasses]);

  /** The titles of rows already read, for the confirm; unknown ids are left out. */
  const targetsFor = useCallback(
    (plan: string, ids: readonly string[]): RepairApplyTarget[] =>
      ids.flatMap((id) => {
        const t = rowTargets.current.get(`${plan}|${id}`);
        return t ? [t] : [];
      }),
    []
  );

  /**
   * The first applicable rows of the plan (less those settled), read for the
   * apply-all confirm to name. One small read: the confirm still comes before
   * every id is collected. A failed read gives none and the confirm shows the
   * count alone; the apply itself reports a read that keeps failing.
   */
  const previewApplicable = useCallback(
    async (
      fixerId: string,
      plan: string,
      settled: ReadonlySet<string>,
      rowClass?: string
    ): Promise<RepairApplyTarget[]> => {
      try {
        const p = await api.getRepairPlanRows(fixerId, plan, {
          filter: 'applicable',
          offset: 0,
          limit: Math.min(api.REPAIRS_ROWS_MAX_LIMIT, REPAIRS_APPLY_NAMED_ROWS + settled.size),
          rowClass,
        });
        noteRowClasses(plan, p.rows);
        return p.rows.filter((r) => !r.skipped && !settled.has(r.row_id)).map(repairApplyTarget);
      } catch {
        return [];
      }
    },
    [noteRowClasses]
  );

  const isPlanOnly = useCallback(
    (id: string) => fixers.find((f) => f.id === id)?.plan_only === true,
    [fixers]
  );

  const dispatch = useCallback(
    (action: RepairsAction) => {
      // A fixer that only previews has no apply: the server answers 409, and
      // the lane shows no control that would send one. A stray dispatch is
      // dropped here too, so no confirm dialog opens for a run that cannot be.
      if (action.type !== 'runTrial' && isPlanOnly(action.fixerId)) return;
      switch (action.type) {
        case 'runTrial':
          void runTrial(action.fixerId, action.params);
          return;
        case 'applyRows': {
          const ids = action.rowIds.filter((id) => !settledRowIds.has(id));
          if (ids.length === 0) return;
          const targets = targetsFor(action.planOpId, ids);
          if (
            !window.confirm(repairApplyConfirmMessage(ids.length, fixerTitle(action.fixerId), targets))
          ) {
            return;
          }
          void runApply(action.fixerId, action.planOpId, async () => ids);
          return;
        }
        case 'applyAllApplicable': {
          // The count is the stored plan's own tally (which does not change)
          // less the rows this session already settled: exact before a single
          // id is collected, so the confirm comes first and a cancel sends
          // nothing. The confirm names the first rows, read in one small
          // request (the ids are still collected only after the yes).
          const n = remainingApplicable ?? 0;
          if (n === 0 || preparingApplyRef.current) return;
          preparingApplyRef.current = true;
          setPreparingApplyFor(action.fixerId);
          const settled = new Set(settledRowIds);
          void (async () => {
            let confirmed: boolean;
            try {
              const targets = await previewApplicable(
                action.fixerId,
                action.planOpId,
                settled,
                action.rowClass
              );
              confirmed = window.confirm(
                repairApplyConfirmMessage(n, fixerTitle(action.fixerId), targets)
              );
            } finally {
              preparingApplyRef.current = false;
              setPreparingApplyFor(null);
            }
            if (!confirmed) return;
            await runApply(action.fixerId, action.planOpId, () =>
              collectApplicableIds(action.fixerId, action.planOpId, settled, action.rowClass)
            );
          })();
          return;
        }
        case 'ownerApplyRow': {
          // One row, its own endpoint: the server mints a one-shot grant only
          // for an interactive owner sign-in and refuses anything else.
          if (settledRowIds.has(action.rowId)) return;
          const msg = repairOwnerApplyConfirmMessage(
            action.title,
            fixerTitle(action.fixerId),
            action.reason
          );
          if (!window.confirm(msg)) {
            return;
          }
          void runApply(
            action.fixerId,
            action.planOpId,
            async () => [action.rowId],
            (fixerId, plan, rowIds) => api.startRepairOwnerApply(fixerId, plan, rowIds[0])
          );
          return;
        }
      }
    },
    [
      collectApplicableIds,
      fixerTitle,
      isPlanOnly,
      previewApplicable,
      remainingApplicable,
      runApply,
      runTrial,
      settledRowIds,
      targetsFor,
    ]
  );

  // The result belongs to the plan it was applied from, and to the plan the
  // server refreshed it into (replan_op_id): the rows it wrote leave the list
  // when that plan loads, but what the apply did stays on screen until the owner
  // dismisses it or starts another trial or apply.
  const selectedResult = selectedFixerId ? applyResults[selectedFixerId] : undefined;
  const applyResult =
    selectedResult &&
    (selectedResult.plan_op_id === planOpId ||
      (selectedResult.replan_op_id !== undefined && selectedResult.replan_op_id === planOpId))
      ? selectedResult
      : null;
  const dismissApplyResult = useCallback(() => {
    if (selectedFixerId) clearApplyResult(selectedFixerId);
  }, [clearApplyResult, selectedFixerId]);

  const appliedRows = applyResult && selectedFixerId ? (appliedTargets[selectedFixerId] ?? []) : [];

  const rowOutcomes = useMemo(() => new Map(Object.entries(planOutcomes)), [planOutcomes]);

  const trial = selectedFixerId ? (trials[selectedFixerId] ?? null) : null;

  return {
    active,
    fixers,
    fixersLoading,
    fixersError,
    unlistedFixerId,
    reloadFixers,
    ownerStatus,
    selectedFixerId: selectedFixer ? selectedFixerId : null,
    urlFixerId: parkedFixerId ?? (selectedFixer ? selectedFixerId : null),
    selectedFixer,
    selectFixer,
    inputFormFixerId,
    closeInputForm,
    planOpId,
    trial,
    trials,
    filter,
    setFilter,
    rowClass,
    setRowClass,
    applyUrlSeed,
    sort,
    setSort,
    offset,
    pageSize,
    setOffset,
    setPageSize,
    page: currentPage,
    rows,
    // Only meaningful while there is a plan to load: a fetch cut off by a
    // switch to a fixer with no plan would otherwise leave the flag stuck.
    rowsLoading: rowsLoading && planOpId !== null,
    rowsError: planOpId !== null ? rowsError : null,
    rowsNeedRerun: planOpId !== null && rowsNeedRerun,
    // Stale once the next read clears rowsError, so it is read only with one.
    rowsForbidden: planOpId !== null && rowsError !== null && rowsForbidden,
    reloadRows,
    selectedRowIds,
    toggleRow,
    selectPage,
    selectRows,
    clearSelection,
    applying: applyingFor !== null && applyingFor === selectedFixerId,
    applyPreparing: preparingApplyFor !== null && preparingApplyFor === selectedFixerId,
    applyError: selectedFixerId ? (applyErrors[selectedFixerId] ?? null) : null,
    settledRowIds,
    remainingApplicable,
    applyResult,
    dismissApplyResult,
    appliedRows,
    rowOutcomes,
    dispatch,
  };
}
