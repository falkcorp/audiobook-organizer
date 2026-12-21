// file: web/src/stores/useOperationsStore.ts
// guid: 2a3b4c5d-6e7f-8a9b-0c1d-2e3f4a5b6c7d

import { create } from 'zustand';
import * as api from '../services/api';
import { useAppStore } from '@mediacore/shell';
import { isTerminal } from '../utils/operationPolling';
import { groupOperations, type OperationGroup } from '@mediacore/shell';
import { systemRunIds } from '../utils/systemRuns';
import { operationDisplayName } from '../components/layout/operationsFormat';

export interface ActiveOperation {
  id: string;
  /** def_id is the canonical operation identifier, e.g.
   *  "maintenance.purge-deleted". Use this for equality checks like
   *  `op.def_id === 'scan'`. Kept separate from the legacy `type`
   *  field so existing call sites that match on the old short name
   *  ('scan', 'ol_dump_import') keep working. */
  def_id?: string;
  /** Plugin namespace, e.g. "scheduler", "maintenance". */
  plugin?: string;
  /** Legacy short type code (e.g. 'scan', 'ol_dump_import'). Old call
   *  sites filter on this; keep as-is. For NEW filters prefer def_id. */
  type: string;
  /** Human-readable label for UI display ("Purge soft-deleted books",
   *  "Organize", etc.). Sourced from the OperationDef
   *  DisplayName on the backend. Use this in render code instead of
   *  type. */
  displayName?: string;
  status: string;
  progress: number;
  total: number;
  message: string;
  startedAt?: number; // timestamp ms
  /** finishedAt is completed_at in ms, set only for ops that have ended. It is
   *  the sort key for the history sections on the Activity page: without it the
   *  server-loaded ops carry no time at all (fromV2 dropped every timestamp
   *  until 2026-09-08) and a day of finished jobs renders in map order. */
  finishedAt?: number; // timestamp ms
  resumed?: boolean;
  // Run fields (populated from core's task timeline)
  parent_id?: string | null;
  current_phase?: string | null;
  current_item?: string | null;
  /** 0 = alert (shows in bell badge), 1 = activity-only (no bell badge) */
  notify_level?: number;
  /** True when the row is waiting for a decision (interrupted_ask) and its
   *  definition can take "Finish without resuming". Server-computed
   *  (OperationV2.can_finish); the Activity page offers the button from it. */
  canFinish?: boolean;
  /** True while a cancelled run is stopping (OperationV2.stopping); `status` still says running. */
  stopping?: boolean;
  /** Set ONLY on the synthetic rows groupOperations builds. Its presence means
   *  this row stands for several real operations and its id names no record on
   *  the server — anything that fetches, cancels or refreshes by id must check
   *  it first. Absent on every operation that came from the API. */
  group?: OperationGroup;
}

export interface OperationLogEvent {
  op_id: string;
  level: string;
  message: string;
  created_at: string;
  sequence: number;
}

interface OperationsState {
  operations: Record<string, ActiveOperation>; // Keyed by id
  /** activeOperations is EVERY op in the loaded 24-hour window, finished ones
   *  included — the name predates the window and is not what it says. Use it
   *  when you want the whole timeline; use liveOperations when you mean
   *  "running right now". */
  activeOperations: ActiveOperation[];
  /** liveOperations is the subset that has not reached a terminal status.
   *  This is what a count labelled "active" and a poll interval must read:
   *  activeOperations returned 91 on a page whose jobs had all finished. */
  liveOperations: ActiveOperation[];
  /** alertOperations contains only ops with notify_level === 0 (NotifyAlert).
   *  Use this for the bell badge count. */
  alertOperations: ActiveOperation[];
  /** groupedOperations is activeOperations with runs of consecutive same-kind
   *  operations folded under synthetic parent rows — see operationGrouping.ts.
   *  It is a SEPARATE array on purpose: Library.tsx, OpenLibraryDumps,
   *  and OperationActivityPanel all look ops up by id in
   *  activeOperations, and a synthetic row (whose id names no server record)
   *  has no business in their results. Read this from anything that RENDERS a
   *  list of operations; read activeOperations from anything that resolves one. */
  groupedOperations: ActiveOperation[];
  /** systemRunIds are the window's system runs (utils/systemRuns.ts): the
   *  activity-only housekeeping a person did not start (integrations health,
   *  update checks, prunes, scheduled walks). The Activity page lists them in
   *  its System section; the bell leaves them out
   *  (isSystemRow). */
  systemRunIds: ReadonlySet<string>;
  /** loadError is the message of the most recent FAILED loadFromServer, or null
   *  once a load has succeeded since. It is set alongside the previous list,
   *  never instead of it: a refresh that fails keeps whatever operations the
   *  UI already had and flags them as possibly stale, so the bell and the
   *  Activity page can say "couldn't refresh" rather than "no operations" — the
   *  two looked identical until 2026-09-11 (WEB-05). */
  loadError: string | null;
  /** The latest live log line of any operation. Nothing sets it while core's
   *  task routes have no event stream (F6 feeds it from core.task.log-appended.v1);
   *  until then the viewers re-read a live op's log themselves. */
  latestLogEvent: OperationLogEvent | null;
  polling: boolean;
  /** The live-updates timer, kept here so stopLiveUpdates can clear it. */
  _liveTimer: ReturnType<typeof setTimeout> | null;

  startPolling: (operationId: string, type: string, resumed?: boolean) => void;
  /** beginOptimistic inserts a placeholder queued op IMMEDIATELY so the bell
   *  reflects user intent before any network round-trip completes.
   *  Returns a synthetic id ("optimistic-…") that callers must hand back to
   *  reconcileOptimistic once the server returns the real operation id. */
  beginOptimistic: (type: string) => string;
  /** reconcileOptimistic finalises a placeholder. If realId is non-null the
   *  placeholder is renamed in place (so the next timeline load lands on it) and the
   *  normal startPolling side-effects (toast, server refresh) fire. If
   *  realId is null the placeholder is removed silently — used when the
   *  API call failed or returned no operation_id (e.g. nothing to do). */
  reconcileOptimistic: (tempId: string, realId: string | null) => void;
  removeOperation: (operationId: string) => void;
  updateOperation: (op: ActiveOperation) => void;
  loadFromServer: () => Promise<void>;
  /** startLiveUpdates polls the timeline (loadFromServer) until stopLiveUpdates:
   *  every LIVE_POLL_MS while any operation is live, every IDLE_POLL_MS otherwise.
   *  Core's task routes have no event stream yet (F6), so this is how the bell
   *  hears about runs nobody in this tab started. Calling it again while it runs
   *  is a no-op. */
  startLiveUpdates: () => void;
  stopLiveUpdates: () => void;
}

/** The timeline poll while an operation is live, and while none is. */
export const LIVE_POLL_MS = 3000;
export const IDLE_POLL_MS = 15000;

// Converts v2 operation to unified ActiveOperation.
//
// The legacy `type` field used to be set from `op.plugin`, which made every
// scheduler op render as "scheduler" (the plugin namespace) in the UI even
// though the def_id and display_name carried the real identity. We now
// derive `type` from the def_id's tail segment ("maintenance.purge-deleted"
// → "purge-deleted") so existing equality checks like
// `op.type === 'scan'` keep working when the def_id is just "scan", while
// the bare-plugin display is fixed. The full def_id and the curated
// display_name are also exposed for code that wants them.
/** msOrUndefined converts one of the API's ISO-8601 timestamps to the epoch-ms
 *  number ActiveOperation stores. The conversion is the point: ActiveOperation's
 *  time fields are `number` (formatETA does Date.now() - startedAt) while the
 *  wire sends strings, so assigning one straight through yields NaN out of every
 *  arithmetic use and renders as "NaN s left" rather than failing visibly. */
function msOrUndefined(iso: string | null | undefined): number | undefined {
  if (!iso) return undefined;
  const ms = Date.parse(iso);
  return Number.isNaN(ms) ? undefined : ms;
}

function fromV2(op: api.OperationV2): ActiveOperation {
  const defID = op.def_id ?? '';
  // Strip plugin prefix for back-compat with old `op.type === 'scan'` checks.
  const shortType = defID.includes('.') ? defID.slice(defID.indexOf('.') + 1) : defID || op.plugin;
  return {
    id: op.id,
    def_id: defID,
    plugin: op.plugin,
    type: shortType,
    displayName: op.display_name,
    status: op.status,
    progress: op.progress_current ?? 0,
    total: op.progress_total ?? 0,
    message: op.progress_message ?? op.display_name ?? '',
    // started_at is null for a queued op, so fall back to queued_at — the
    // Pending section still wants to say how long something has been waiting.
    startedAt: msOrUndefined(op.started_at) ?? msOrUndefined(op.queued_at),
    finishedAt: msOrUndefined(op.completed_at),
    parent_id: op.parent_id,
    current_phase: op.current_phase,
    current_item: op.current_item,
    notify_level: op.notify_level ?? 0,
    canFinish: op.can_finish ?? false,
    stopping: op.stopping ?? false,
  };
}

// Helper to derive activeOperations and alertOperations arrays from operations map
function deriveOperationArrays(operations: Record<string, ActiveOperation>): {
  activeOperations: ActiveOperation[];
  liveOperations: ActiveOperation[];
  alertOperations: ActiveOperation[];
  groupedOperations: ActiveOperation[];
  systemRunIds: ReadonlySet<string>;
} {
  const all = Object.values(operations);
  const systemIds = systemRunIds(all);
  return {
    // Derived here rather than in the component so the bell and the Activity
    // page cannot disagree about what a group is, and so the fold sees the
    // whole 24-hour window at once — a group split across a pagination
    // boundary would be worse than no grouping at all. Person and system runs
    // are folded apart, so every group is wholly one or the other and lands
    // whole in the System section or outside it.
    groupedOperations: [
      ...groupOperations(all.filter((op) => !systemIds.has(op.id))),
      ...groupOperations(all.filter((op) => systemIds.has(op.id))),
    ],
    systemRunIds: systemIds,
    // NOTE THE NAME IS HISTORICAL: activeOperations is every op in the loaded
    // 24-hour window, finished ones included — it is the whole timeline, not the
    // live set. Callers that mean "running right now" must filter with
    // isTerminal; liveOperations below does it once so they do not each get it
    // wrong. Renaming the field would touch every consumer, so it stays and this
    // comment carries the warning.
    activeOperations: all,
    liveOperations: all.filter((op) => !isTerminal(op.status)),
    alertOperations: all.filter((op) => (op.notify_level ?? 0) === 0),
  };
}

export const useOperationsStore = create<OperationsState>()((set, get) => ({
  operations: {},
  activeOperations: [],
  liveOperations: [],
  alertOperations: [],
  groupedOperations: [],
  systemRunIds: new Set<string>(),
  loadError: null,
  latestLogEvent: null,
  polling: false,
  _liveTimer: null,

  loadFromServer: async () => {
    try {
      // Load from core's task timeline, over the last 24 hours.
      //
      // This REPLACES the operations map below rather than merging into it, so
      // the window it asks for is exactly the history the UI has. It asked for
      // 15 minutes until 2026-09-08, which made the operations list read as
      // EMPTY after every server restart: a quarter-hour window on a
      // just-booted server matches nothing. The records were never lost, but
      // the view discarded them, which looks identical to losing them.
      const v2Ops = await api.getOperationTimeline(api.OPERATION_TIMELINE_WINDOW_MINUTES);

      set(() => {
        const merged: Record<string, ActiveOperation> = {};

        for (const op of v2Ops) {
          merged[op.id] = fromV2(op);
        }

        return {
          operations: merged,
          ...deriveOperationArrays(merged),
          loadError: null,
        };
      });
    } catch (err) {
      // getOperationTimeline throws on a non-2xx and on a network failure
      // (it returned [] for both until 2026-09-11, which made a dead server
      // look like an idle one). Keep the list we have — it is the last thing
      // the server confirmed — and record the failure so the consumers can
      // show it. Replacing the list with nothing here would recreate the
      // exact conflation the throw was added to remove.
      console.error('Failed to load operations from server', err);
      set({ loadError: err instanceof Error ? err.message : String(err) });
    }
  },

  startPolling: (operationId: string, type: string, resumed = false) => {
    const label = operationDisplayName({ type });
    const notify = useAppStore.getState().addNotification;

    notify(resumed ? `${label} resumed` : `${label} started`, 'info');

    // Insert an optimistic entry so the bell shows activity immediately.
    // The next timeline load replaces it with the run's real data.
    const op: ActiveOperation = {
      id: operationId,
      type,
      status: 'queued',
      progress: 0,
      total: 0,
      message: resumed ? 'Resuming...' : 'Starting...',
      startedAt: Date.now(),
      resumed,
    };

    set((state) => {
      const operations = { ...state.operations, [operationId]: op };
      return {
        operations,
        ...deriveOperationArrays(operations),
        polling: true,
      };
    });

    // Trigger a server load shortly after to catch any v2 op registration.
    const loadTimer = setTimeout(() => get().loadFromServer(), 1500);
    // Store for potential cleanup if needed
    return () => clearTimeout(loadTimer);
  },

  beginOptimistic: (type: string) => {
    // crypto.randomUUID is available in all modern browsers; fall back to a
    // timestamp-based id in the unlikely test/SSR case where it is absent.
    const rand =
      typeof globalThis.crypto?.randomUUID === 'function'
        ? globalThis.crypto.randomUUID()
        : `${Date.now()}-${Math.random().toString(36).slice(2)}`;
    const tempId = `optimistic-${rand}`;
    const op: ActiveOperation = {
      id: tempId,
      type,
      status: 'queued',
      progress: 0,
      total: 0,
      message: 'Starting…',
      startedAt: Date.now(),
    };
    set((state) => {
      const operations = { ...state.operations, [tempId]: op };
      return {
        operations,
        ...deriveOperationArrays(operations),
        polling: true,
      };
    });

    // Fire the "started" toast IMMEDIATELY — the click should produce
    // visible feedback before any network round-trip. The reconcile step
    // does not emit a second toast; the catch path can show "Failed".
    const label = operationDisplayName({ type });
    useAppStore.getState().addNotification(`${label} starting…`, 'info');

    return tempId;
  },

  reconcileOptimistic: (tempId: string, realId: string | null) => {
    const existing = get().operations[tempId];
    if (!existing) return;

    if (realId === null) {
      // Failed or no-op — drop the placeholder silently.
      get().removeOperation(tempId);
      return;
    }

    // Rename the placeholder to the real id so the next timeline load lands
    // on the same entry rather than creating a duplicate.
    set((state) => {
      const { [tempId]: _, ...rest } = state.operations;
      const operations = {
        ...rest,
        [realId]: { ...existing, id: realId },
      };
      return { operations, ...deriveOperationArrays(operations) };
    });

    // Server refresh to pick up the real v2 op metadata (display name,
    // notify_level, progress totals). No additional toast — the "starting…"
    // notification already fired from beginOptimistic.
    const refreshTimer = setTimeout(() => get().loadFromServer(), 1500);
    // Store for potential cleanup if needed
    return () => clearTimeout(refreshTimer);
  },

  removeOperation: (operationId: string) => {
    set((state) => {
      const { [operationId]: _, ...remaining } = state.operations;
      return {
        operations: remaining,
        ...deriveOperationArrays(remaining),
        polling: Object.keys(remaining).length > 0,
      };
    });
  },

  updateOperation: (updated: ActiveOperation) => {
    set((state) => {
      const operations = {
        ...state.operations,
        [updated.id]: updated,
      };
      return {
        operations,
        ...deriveOperationArrays(operations),
      };
    });
  },

  startLiveUpdates: () => {
    if (get()._liveTimer !== null) return;
    // One timer at the live cadence; an idle tick only loads once IDLE_POLL_MS
    // has passed since the last load, so a run started from this tab (which
    // makes liveOperations non-empty at once) is followed at the live cadence.
    let lastLoad = Date.now();
    const tick = async () => {
      const live = get().liveOperations.length > 0;
      if (live || Date.now() - lastLoad >= IDLE_POLL_MS) {
        lastLoad = Date.now();
        await get().loadFromServer();
      }
      // stopLiveUpdates ran while the load was in flight.
      if (get()._liveTimer === null) return;
      set({ _liveTimer: setTimeout(tick, LIVE_POLL_MS) });
    };
    set({ _liveTimer: setTimeout(tick, LIVE_POLL_MS) });
  },

  stopLiveUpdates: () => {
    const t = get()._liveTimer;
    if (t !== null) {
      clearTimeout(t);
      set({ _liveTimer: null });
    }
  },
}));
