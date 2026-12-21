// file: web/src/components/review/lanes/useDupesLane.ts
// guid: 5e9c1a74-0d38-4b62-9f15-6c2a8d4b7e31

import {
  startTransition,
  useCallback,
  useDeferredValue,
  useEffect,
  useMemo,
  useRef,
  useState,
} from 'react';
import { serverAnsweredTerm, useDebouncedSearch } from '@mediacore/ui-kit';
import { useRowSelection, type RowSelection } from '@mediacore/ui-kit';
import {
  useServerMatchingCount,
  type ServerMatchingCount,
} from '../../../hooks/useServerMatchingCount';
import * as api from '../../../services/api';
import type { DedupBand, DedupCandidate, DedupStats } from '../../../services/api';
import type { DupesAction } from '../reviewActions';
import { dupesLane } from './dupes';
import { buildClusters, pairIdsWithin, type DupeCluster } from './dupesClusters';
import {
  useClusterOverflow,
  useSeriesSummary,
  type ClusterOverflow,
  type DupesSeries,
} from './useDupesClusterData';
import { keepIdForMerge, keepWhy } from './keepDecision';
import type { Toast } from './useMetadataLane';
import { describeMergeJob, isMergeJobStart } from '../../../utils/mergeJobOutcome';
import { activityOpPath } from '../../../lib/pagePaths';
import { PAGE_SIZE_OPTIONS } from './useMetadataLane';

export { PAGE_SIZE_OPTIONS };

const DEFAULT_PAGE_SIZE = 50;

/**
 * How long the lane waits after the last keystroke before searching.
 *
 * The term gates a NETWORK REQUEST now, so an undebounced box would issue one
 * per character. Matches REGROUP_SEARCH_DEBOUNCE_MS: the two lanes sit side by
 * side in the same panel, and a reviewer who learns the feel of one should not
 * have to relearn it in the other.
 */
export const DUPES_SEARCH_DEBOUNCE_MS = 250;

/**
 * How many rows mount in the first, synchronous pass.
 *
 * Chosen by measurement, not by feel: the load task is ~18 ms of fixed cost
 * plus ~1.4 ms per row, so this many rows is what fits in the first pass while
 * staying under the 50 ms that the longtask API calls a long task -- which is
 * also roughly the point a user starts to feel a freeze. Raising it puts the
 * first paint back over that line; lowering it buys nothing, because the
 * remainder is already off the critical path.
 */
export const FIRST_PAINT_ROWS = 20;

/**
 * Why "merge everything matching this filter" is refused while the
 * both-unmatched triage view is active.
 *
 * The bulk-merge endpoint filters candidates; "both unmatched" is a property of
 * the two BOOKS behind a candidate, so the endpoint cannot express it. Sending
 * the rest of the filter without it would merge a strictly larger set than the
 * reviewer is looking at, and merges are the hardest operation in this system
 * to undo. Refusing is the only safe option -- silently widening a
 * destructive action is the exact failure this whole filter-parity thread
 * exists to prevent.
 */
export const MERGE_ALL_BLOCKED_REASON =
  'The bulk endpoint cannot express "both unmatched", so this would merge more pairs than you can see. Clear that filter first.';

/**
 * Refusal while a search has not settled.
 *
 * Between the keystroke and the server's answer, the rows on screen were
 * narrowed by the LOCAL pass while the server has answered only for the
 * previous term. Merging then sends the previous term -- so the reviewer sees
 * a handful of search hits, presses a button labelled "merge everything
 * matching this filter", and merges the set the filter matched BEFORE they
 * typed. The window is short and the action is irreversible, which is the
 * worst combination to leave open.
 */
export const MERGE_ALL_SEARCH_PENDING_REASON =
  'Still searching. Wait for the results to load before merging everything that matches.';

/**
 * Refusal for the filter-scoped bulk actions (and "Select all N matching")
 * when the status filter is not Pending. Both bulk endpoints are pending-only:
 * a filtered bulk action must not overturn a merged or dismissed verdict
 * (status=Dismissed + "merge everything" used to link every pair a human had
 * marked not-a-duplicate), and under "All" the N on screen would count rows
 * the action never touches.
 */
export const SELECT_ALL_MATCHING_PENDING_ONLY_REASON =
  'Bulk actions over the whole filter work on the Pending status only.';

/** Refusal while the list is loading: `total` is not yet the filter's count. */
export const BULK_LIST_LOADING_REASON =
  'Still loading the list. Wait for it before acting on everything that matches.';

/** The toast for a 409 FILTER_CHANGED: the filter moved since the reviewer confirmed. */
export function filterChangedMessage(matched: number): string {
  return `The list changed — ${matched.toLocaleString()} pair${matched === 1 ? '' : 's'} now match. Nothing was changed; check the list and confirm again.`;
}

export type DedupStatusFilter = 'pending' | 'merged' | 'dismissed' | '';

/**
 * The candidate layers the lane can filter to: every `layer` a book candidate
 * row can carry, so the chips' counts add up to the list's total. Sent verbatim
 * as the `layer` query parameter of the list and bulk endpoints (and matched
 * against the stats rows' `layer`), so these are the server's own strings; the
 * server binds `layer` as a free string, with no allow-list to keep in step.
 *
 * Where each comes from:
 *  - exact / acoustid / embedding: the unified scoring pass (engine.go
 *    layerNameForKind), by the strongest signal on the pair.
 *  - book_signature: the book-signature scan.
 *  - metadata_hash_match: the scanner, for a pair sharing a metadata source hash.
 *  - llm: UpdateCandidateLLM REWRITES the layer of a pair the LLM judged, so a
 *    reviewed pair leaves its collector's layer.
 *  - manual: a pair a human enqueued.
 */
export type DedupLayer =
  'exact' | 'acoustid' | 'embedding' | 'book_signature' | 'metadata_hash_match' | 'llm' | 'manual';
export const DEDUP_LAYERS: readonly DedupLayer[] = [
  'exact',
  'acoustid',
  'embedding',
  'book_signature',
  'metadata_hash_match',
  'llm',
  'manual',
];

/** The confidence bands, in the order the filter chips show them. */
export const DEDUP_BANDS: readonly DedupBand[] = ['CERTAIN', 'HIGH', 'MEDIUM', 'REVIEW'];

/** A URL value as a confidence band, else null. */
export function parseDedupBand(value: string | null | undefined): DedupBand | null {
  return DEDUP_BANDS.find((b) => b === value) ?? null;
}

/** A URL value as a layer: anything that is not a known layer is null, never passed on. */
export function parseDedupLayer(value: string | null | undefined): DedupLayer | null {
  return DEDUP_LAYERS.find((l) => l === value) ?? null;
}

export interface DupesFilters {
  /** Server-side. */
  band: DedupBand | null;
  /**
   * Server-side, and sent to the bulk endpoints too. Seeded from `?layer=` once
   * (see DupesUrlFilters) and then owned by this hook; ReviewWorkspace mirrors it
   * back into `?layer=`, so a chip click reaches the URL through that mirror.
   */
  layer: DedupLayer | null;
  /** Server-side. */
  status: DedupStatusFilter;
  /** Server-side, but NOT expressible to the bulk endpoint -- see above. */
  bothUnmatched: boolean;
  /** Server-side since the ?book= deep link was fixed. */
  entityId: string | null;
  /**
   * Server-side as of the `q` parameter, so "no results" now means "not in the
   * queue" rather than "none on this page", and `total` counts matches. Before
   * that, this searched only the rows already fetched: 50 of 40,251 candidates
   * in production, or 0.12% of the queue per page.
   *
   * Debounced by DUPES_SEARCH_DEBOUNCE_MS before it is sent; the raw value
   * stays here so the text field never lags the typist. A local pass over the
   * already-loaded rows covers that debounce window and then STANDS DOWN --
   * see the `filtered` derivation, where standing down is a correctness
   * requirement rather than an optimisation.
   */
  search: string;
}

/**
 * The filters this hook owns as state. `band` and `entityId` are deliberately
 * absent: the URL owns those, and they are passed in.
 */
export type LocalDupesFilters = Omit<DupesFilters, 'band' | 'entityId'>;

/**
 * The two filters the URL owns, passed in rather than mirrored into state.
 *
 * Mirroring them was a real defect, not a style choice. The panel synced
 * URL -> filters in an effect, so arriving at `?book=X` rendered once with no
 * entity filter, fired a fetch for the ENTIRE unfiltered pending set, then
 * corrected itself and fetched again. On a large library that first request is
 * the expensive one, and it is pure waste. Deriving makes the first render
 * already correct, so a deep link costs exactly one fetch.
 */
export interface DupesUrlFilters {
  band: DedupBand | null;
  entityId: string | null;
  /**
   * A SEED, unlike the two above: read once, on the hook's first render, to
   * start the layer filter. After that the layer is this hook's own state, so a
   * later change to this value is ignored here. The workspace carries it the rest
   * of the way: it mirrors the layer into `?layer=` (the chips write the URL
   * through that mirror) and applies a `?layer=` change that arrives later with
   * `setFilters({ layer })`.
   */
  layer?: DedupLayer | null;
  /**
   * `?compare=<candidate id>`: a SEED for the compare drawer, read on the first
   * render. The workspace mirrors the drawer back to the URL; a later change to
   * this value is ignored (see `openDrawer` for a URL change that arrives later).
   */
  compare?: number | null;
  /** `?ctab=`: the drawer tab to open on, as an index. Seeds with `compare`. */
  compareTab?: number | null;
  /**
   * `?group=series`: a SEED for the Clusters view's By-series toggle, read on the
   * first render. The workspace mirrors the toggle to the URL while the Clusters
   * view is showing and applies a later URL change with `setBySeries`.
   */
  bySeries?: boolean;
}

const NO_URL_FILTERS: DupesUrlFilters = { band: null, entityId: null, layer: null };

const INITIAL_FILTERS: LocalDupesFilters = {
  layer: null,
  status: 'pending',
  bothUnmatched: false,
  search: '',
};

export interface DupesLane {
  loading: boolean;
  error: string | null;

  /** The loaded page, after the client-side search narrows it. */
  candidates: DedupCandidate[];
  /** Server count for the current server-side filter. Not the page length. */
  total: number;

  /** 1-based, matching MetadataLane. The source was 0-based only to feed MUI's TablePagination. */
  page: number;
  totalPages: number;
  pageSize: number;
  setPage: (p: number) => void;
  setPageSize: (n: number) => void;

  filters: DupesFilters;
  /**
   * The search term the visible rows were fetched with (the debounced, settled
   * value). Differs from `filters.search` while the reviewer is still typing.
   */
  appliedSearch: string;
  /**
   * Patches only the filters this hook owns. `band` and `entityId` are not
   * accepted -- they live in the URL, and the caller changes them by navigating.
   */
  setFilters: (patch: Partial<LocalDupesFilters>) => void;
  /**
   * Pending candidates across the whole library, ignoring every filter. Shown
   * beside `total` so a narrow filter reads as "12 of 4,300" rather than "12".
   *
   * NOT a per-band breakdown. The stats endpoint groups by entity_type, layer
   * and status -- there is no band dimension in the schema -- so the source's
   * deriveBandCounts returned a hardcoded zero for every band and only the
   * total was real. Reproducing that shape here would ship a map whose name
   * promises counts it cannot contain.
   */
  pendingTotal: number;
  /**
   * BOOK pairs per layer at the CURRENT status filter, from the same stats the
   * hook already fetches (no extra request). The stats are grouped by status,
   * so the counts follow `filters.status` (every status when it is ''): a chip
   * opens the rows it counts, which stayed true of a pending-only count only
   * while the status filter happened to be Pending. Unfiltered by every other
   * control, like `pendingTotal`.
   */
  countByLayer: Record<DedupLayer, number>;
  /**
   * Every BOOK pair at the current status filter whatever its layer: what
   * "All layers" opens. Equals the sum of `countByLayer` unless a layer string
   * the lane does not know exists, which is then the gap a chip is missing.
   */
  layerTotal: number;

  /**
   * The explicit selection. EMPTY in all-matching mode -- read
   * `selection.allMatching` / `selection.selectedCount` before acting on it.
   */
  selectedIds: ReadonlySet<number>;
  /** The full selection model: header checkbox, cross-page mode, shift range. */
  selection: RowSelection<number>;
  /**
   * Non-null when "Select all N matching" must not be offered, and why: the
   * bulk endpoints cannot express the filter, a search is still settling, or
   * the status filter is not Pending.
   */
  selectAllMatchingDisabledReason: string | null;
  /**
   * `shiftKey` comes from the row so a shift-click sets every row between the
   * last one clicked and this one to the anchor's state, the way a file list
   * does. `index` is accepted for the spine's call shape; the anchor is a
   * candidate id (see useRowSelection), so it is not needed.
   */
  toggleSelect: (id: number, index?: number, shiftKey?: boolean) => void;
  /** Selects every row currently on screen -- which the search may have narrowed. */
  selectAllVisible: () => void;
  clearSelection: () => void;

  /** Row the j/k shortcuts act on. Index into `candidates`. */
  focusedIndex: number;
  setFocusedIndex: (i: number) => void;

  drawerCandidateId: number | null;
  setDrawerCandidateId: (id: number | null) => void;
  /** The open drawer's tab index; 0 for any candidate it was not chosen for. */
  drawerTab: number;
  setDrawerTab: (tab: number) => void;
  openDrawer: (id: number | null, tab?: number) => void;
  shortcutHelpOpen: boolean;
  setShortcutHelpOpen: (open: boolean) => void;

  /** The server's count for the filter-scoped bulk actions; see countMatching in the hook. */
  countMatching: (signal?: AbortSignal) => Promise<number>;
  /**
   * The server's count behind "Select all N matching" and the cross-page
   * selected count: `selection.totalMatching` uses it once it is ready. Lets
   * the panel say "counting" instead of showing the list's total.
   */
  matchingCount: ServerMatchingCount;

  /** A destructive bulk action is in flight; a second must not overlap it. */
  busy: boolean;

  /**
   * Non-null when `mergeAllFiltered` must not be offered, and why. The reason
   * is the message, so the UI never has to invent one.
   */
  mergeAllFilteredDisabledReason: string | null;

  /**
   * The Clusters view. `clusters` are the connected components of the loaded
   * page's pairs (empty unless the hook was told the view is showing).
   * `clusterOverflow` says how many more pairs a cluster's books have on other
   * pages; `bySeries` / `series` are the By-series toggle and its list.
   */
  clusters: DupeCluster[];
  clusterOverflow: (cluster: DupeCluster) => ClusterOverflow;
  bySeries: boolean;
  setBySeries: (on: boolean) => void;
  series: DupesSeries;
  /**
   * Selects or deselects pairs by id: the cluster card's checkbox. Leaves
   * all-matching mode like any manual change, so the selected count stays true.
   */
  setPairsSelected: (ids: readonly number[], on: boolean) => void;

  /** How many pairs are skipped for now (hidden, and left out of every bulk action). */
  skippedCount: number;

  verbs: (typeof dupesLane)['verbs'];
  dispatch: (action: DupesAction) => void;
  refresh: () => void;
}

/**
 * The duplicate-candidate lane's data layer.
 *
 * Deliberately NOT shaped like useMetadataLane, though the two sit side by side.
 * That lane fetches every cached row once and slices client-side, so its page
 * clamp can be DERIVED (`Math.min(requestedPage, totalPages)`) from an array it
 * already holds. Here `total` comes from the server, so a clamp would mean a
 * refetch and `page` stays plain state. Likewise the stale-response guard: the
 * metadata lane discards late responses by fetch id, this one aborts them, which
 * is strictly better and is kept rather than unified.
 *
 * @param clusterView Whether the Clusters view is showing. Gates the two extra
 *               fetches that view needs (other-page pair counts, the series
 *               summary); false means the lane makes exactly the requests it
 *               always did.
 * @param active Whether to fetch and bind shortcuts. The workspace passes
 *               `lane === 'dupes'` so switching lanes neither keeps fetches in
 *               flight nor leaves a window key listener stealing `j`.
 */
export function useDupesLane(
  toast: Toast,
  active = true,
  urlFilters: DupesUrlFilters = NO_URL_FILTERS,
  clusterView = false
): DupesLane {
  const [candidates, setCandidates] = useState<DedupCandidate[]>([]);
  const [total, setTotal] = useState(0);
  const [stats, setStats] = useState<DedupStats[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  // `layer` is seeded from the URL here, once (the lazy initialiser runs on the
  // first render only). It is hook state from then on; ReviewWorkspace mirrors it
  // into `?layer=` and applies a later URL change through `setFilters`.
  const [localFilters, setFiltersState] = useState<LocalDupesFilters>(() => ({
    ...INITIAL_FILTERS,
    layer: urlFilters.layer ?? null,
  }));
  const [page, setPageState] = useState(1);
  const [pageSize, setPageSizeState] = useState(DEFAULT_PAGE_SIZE);
  const [focusedIndexState, setFocusedIndex] = useState(0);
  const [drawerCandidateId, setDrawerCandidateId] = useState<number | null>(
    () => urlFilters.compare ?? null
  );
  // The drawer's tab belongs to ONE candidate: opening another pair starts on the
  // first tab again. Held with the id it was chosen for and read back only while
  // that id is open, so there is no reset to forget (and nothing to clobber a tab
  // the URL asked for).
  const [drawerTabChoice, setDrawerTabChoice] = useState<{ id: number | null; tab: number }>(
    () => ({
      id: urlFilters.compare ?? null,
      tab: urlFilters.compareTab ?? 0,
    })
  );
  const drawerTab = drawerTabChoice.id === drawerCandidateId ? drawerTabChoice.tab : 0;
  const setDrawerTab = useCallback(
    (tab: number) => setDrawerTabChoice({ id: drawerCandidateId, tab }),
    [drawerCandidateId]
  );
  /** Open (or close, with null) the drawer on a given tab: a URL change arriving while mounted. */
  const openDrawer = useCallback((id: number | null, tab = 0) => {
    setDrawerCandidateId(id);
    setDrawerTabChoice({ id, tab });
  }, []);
  const [shortcutHelpOpen, setShortcutHelpOpen] = useState(false);
  const [busy, setBusy] = useState(false);

  /**
   * Candidates whose decision has been dispatched but whose refetch has not
   * landed yet. Filtered out of `visible` immediately.
   *
   * This is a correctness guard, not a rendering nicety. `m` fires an async
   * merge and returns; until the refetch lands, `candidates` still holds the
   * row and it still reads `status: 'pending'`, so a second `m` at the same
   * focus index merges the SAME pair twice -- while the pair the reviewer
   * meant to decide second stays untouched and unnoticed. Merges cannot be
   * undone, so "decided twice, and one pair silently skipped" is the worst
   * outcome this lane can produce.
   *
   * Removing the row makes its id unreachable from the key handler, which
   * closes the race, advances focus to the next pending pair for free, and
   * takes the refetch off the critical path of a keyboard-speed reviewer.
   */
  const [decidedIds, setDecidedIds] = useState<Set<number>>(() => new Set());

  /**
   * Pairs skipped for now (the owner, 2026-12-21: "some things I want to skip
   * for now so I can apply the rest of the page"). Unlike `decidedIds` these
   * are never reconciled against a refetch: nothing was decided, so the server
   * still lists them, and they stay out of sight -- and out of every bulk
   * action, cross-page ones included via exclude_ids -- until "Show skipped".
   */
  const [skippedIds, setSkippedIds] = useState<Set<number>>(() => new Set());

  const filters: DupesFilters = useMemo(
    () => ({ ...localFilters, band: urlFilters.band, entityId: urlFilters.entityId }),
    [localFilters, urlFilters.band, urlFilters.entityId]
  );
  const [reloadToken, setReloadToken] = useState(0);

  // A URL filter change invalidates the page number and the selection, exactly
  // as setFilters does for the local ones. This runs DURING render rather than
  // in an effect on purpose: React re-renders immediately without committing,
  // so the fetch effect sees page 1 on its first run. An effect would fetch
  // page N, then fetch page 1 -- the bug this whole change removes, relocated.
  const urlFilterKey = `${urlFilters.band ?? ''}\u0000${urlFilters.entityId ?? ''}`;
  const [prevUrlFilterKey, setPrevUrlFilterKey] = useState(urlFilterKey);
  if (prevUrlFilterKey !== urlFilterKey) {
    setPrevUrlFilterKey(urlFilterKey);
    setPageState(1);
    // The selection resets itself: urlFilterKey is part of its resetKey.
    setFocusedIndex(0);
  }

  // The settled term actually sent to the server. The raw value drives the
  // text field so typing never lags; this is what the fetch is keyed on.
  const debouncedSearch = useDebouncedSearch(filters.search, DUPES_SEARCH_DEBOUNCE_MS);

  // The term the rows currently in `candidates` were fetched with. Read by
  // `filtered` to decide whether the local pass has been superseded.
  const [appliedSearch, setAppliedSearch] = useState('');

  // A settled search term invalidates the page number for the same reason a
  // URL filter does: page 5 of the old result set is not page 5 of the new one.
  // Keyed on the DEBOUNCED term, not the raw one, so it fires once per search
  // rather than once per keystroke -- resetting the page and clearing the
  // selection on every character would fight the typist. Runs during render,
  // matching the block above: an effect would fetch page N and then fetch
  // page 1.
  const [prevSearchKey, setPrevSearchKey] = useState(debouncedSearch);
  if (prevSearchKey !== debouncedSearch) {
    setPrevSearchKey(debouncedSearch);
    setPageState(1);
    // The selection resets itself: debouncedSearch is part of its resetKey.
    setFocusedIndex(0);
  }

  const abortRef = useRef<AbortController | null>(null);

  // -------------------------------------------------------------------------
  // Fetch
  // -------------------------------------------------------------------------

  useEffect(() => {
    if (!active) return;
    abortRef.current?.abort();
    const ctrl = new AbortController();
    abortRef.current = ctrl;

    setLoading(true);
    setError(null);

    const params: Parameters<typeof api.getDedupCandidates>[0] = {
      // Book pairs only: this lane merges and dismisses BOOK duplicates, and
      // the bulk endpoints are book-only. Listing every entity type made the
      // total count pending AUTHOR pairs the bulk count never sees.
      entity_type: 'book',
      status: filters.status || undefined,
      limit: pageSize,
      offset: (page - 1) * pageSize,
      include_breakdown: true,
      include_books: true,
    };
    if (filters.band) params.band = filters.band;
    if (filters.layer) params.layer = filters.layer;
    if (filters.bothUnmatched) params.both_unmatched = true;
    if (filters.entityId) params.entity_id = filters.entityId;
    if (debouncedSearch.trim()) params.q = debouncedSearch.trim();

    api
      .getDedupCandidates(params, { signal: ctrl.signal })
      .then((res) => {
        if (ctrl.signal.aborted) return;
        const next = res.candidates ?? [];
        setCandidates(next);
        // Retire local suppressions the server has caught up with, and ONLY
        // those. Decisions and refetches interleave: a row decided while this
        // request was in flight was still pending when the query ran, so it
        // comes back in `next`. Clearing the set wholesale would resurrect it
        // as pending and re-arm the very double-merge the set exists to
        // prevent. Intersecting instead is self-healing -- a suppression lives
        // exactly as long as the server disagrees with it -- and keeps the set
        // bounded by the page size rather than growing across a session.
        setDecidedIds((prev) => {
          if (prev.size === 0) return prev;
          const live = new Set(next.map((c) => c.id));
          const kept = new Set([...prev].filter((id) => live.has(id)));
          return kept.size === prev.size ? prev : kept;
        });
        setTotal(res.total ?? 0);
        // Record the term THESE rows answer for, so the local pass in
        // `filtered` knows it has been superseded and stands down.
        setAppliedSearch(debouncedSearch);
        setLoading(false);
      })
      .catch((err: unknown) => {
        // An abort is this hook cancelling its own request, not a failure the
        // reviewer should see. Surfacing it would flash an error banner on every
        // filter keystroke.
        if (ctrl.signal.aborted) return;
        setError(err instanceof Error ? err.message : 'Failed to load duplicate candidates');
        setLoading(false);
        // Fail TOTALLY, not partially. Keeping the previous rows would leave
        // the error banner sitting above a list that answers a DIFFERENT term,
        // under a total counted for that other term -- and because the local
        // pass keeps running until the server answers, what shows is a
        // narrowed subset of it. Three plausible-looking rows under "40,251
        // candidates match this filter" is exactly the wrong-but-plausible
        // answer server-side search was added to remove. An empty list beneath
        // an error is unambiguous.
        setCandidates([]);
        setTotal(0);
        // Stand the local pass down too: it has nothing left to narrow, and
        // leaving it armed would keep this term looking unanswered forever.
        setAppliedSearch(debouncedSearch);
      });

    return () => ctrl.abort();
  }, [
    active,
    filters.status,
    filters.band,
    filters.layer,
    filters.bothUnmatched,
    filters.entityId,
    debouncedSearch,
    page,
    pageSize,
    reloadToken,
  ]);

  useEffect(() => {
    if (!active) return;
    let cancelled = false;
    api
      .getDedupStats()
      .then((res) => {
        if (!cancelled) setStats(res.stats ?? []);
      })
      .catch(() => {
        // Band counts are decoration on the filter chips. Failing to load them
        // must not blank the lane, so this is swallowed on purpose.
      });
    return () => {
      cancelled = true;
    };
  }, [active, reloadToken]);

  const refresh = useCallback(() => setReloadToken((t) => t + 1), []);

  // The Clusters view's By-series toggle picks between two lists. It is seeded
  // from `?group=series` and mirrored back by ReviewWorkspace (only while the
  // Clusters view is the one showing, since it means nothing elsewhere).
  const [bySeries, setBySeries] = useState(() => urlFilters.bySeries ?? false);
  const series = useSeriesSummary(active && clusterView && bySeries, reloadToken, toast, refresh);

  // -------------------------------------------------------------------------
  // Derived
  // -------------------------------------------------------------------------

  /**
   * The search term the LOCAL pass is keyed on, deliberately one render behind
   * the debounced term.
   *
   * MEASURED, not stylistic. Re-filtering at the 100-row page cap unmounts ~99
   * rows and mounts ~99 more in one synchronous render. On a prod build that
   * was ONE 215 ms main-thread task -- a visible stall, and the thing that made
   * this lane feel slow at 50 and 100 rows while the metadata and regroup lanes
   * blocked for 0 ms.
   *
   * Deferring lets React 19 treat that re-render as a transition and yield
   * between rows. Measured on the benchmark-review-lanes harness at N=100, this
   * ALONE:
   *
   *   blocked main-thread time  770 ms -> 54 ms
   *   longest single task       215 ms -> 66 ms
   *   at N=50                   269/116 ms -> 0/0 ms
   *   wall-clock to settle      43 ms -> 84 ms
   *
   * The wall-clock RISE is the trade and it is the right one: the work is two
   * passes instead of one, but no single pass owns the main thread long enough
   * to feel.
   *
   * STILL LOAD-BEARING after search moved server-side, though it fires far less
   * often. It is now layered on the DEBOUNCED term rather than the raw one, so
   * the big re-filter happens at most once per search instead of once per
   * keystroke -- and when it does happen it is still a ~99-row swap, which is
   * exactly the task this measurement is about. Debouncing changes how OFTEN;
   * deferring changes how MUCH it blocks. They are not substitutes.
   *
   * SAFETY NOTE, because it looks like a hazard and is not. `selectAllOnScreen`
   * below deliberately reads `visible` rather than the whole page, so a
   * reviewer can never bulk-merge rows they cannot see. `visible` is derived
   * from THIS deferred value, and the rows on screen are rendered from the same
   * `visible` in the same pass -- so the two cannot disagree, including during
   * the transition window.
   */
  const deferredSearch = useDeferredValue(debouncedSearch);

  /**
   * The loaded page, minus locally-decided rows, minus anything the local
   * search pass excludes WHILE that pass is still meaningful.
   *
   * The local pass covers exactly one window: from the moment the debounce
   * fires until the server's answer for that term lands. It removes the round
   * trip from the felt latency; it is not a second opinion on the results.
   *
   * Once the server HAS answered for this term it must stand down, and that is
   * a correctness requirement rather than an optimisation. The server's
   * predicate is strictly wider than this one: it matches author names, which
   * it resolves through the author table, while this local predicate does not
   * look at author_name. (Loaded rows do carry author_name now: the candidate
   * endpoints send it, resolved the way the audiobooks endpoints resolve it.
   * Until they did, the optional read yielded undefined and `?? ''` swallowed
   * it. The TS declaration stays: it is how the audiobooks endpoints' field is
   * typed.) Left running, this filter
   * would throw away every row the server matched on author: `total` says 12,
   * the list shows 0, and the row stays unfindable -- the exact defect
   * server-side search was added to fix, wearing a different hat.
   */
  const filtered = useMemo(() => {
    const decided = (rows: DedupCandidate[]) =>
      decidedIds.size === 0 && skippedIds.size === 0
        ? rows
        : rows.filter((c) => !decidedIds.has(c.id) && !skippedIds.has(c.id));
    const q = deferredSearch.trim().toLowerCase();
    if (!q || serverAnsweredTerm(appliedSearch, q)) return decided(candidates);
    // author_name is deliberately absent -- see above: the server owns author
    // matching, and this window is only for the fields that need no round trip.
    const hay = (c: DedupCandidate) =>
      [
        c.entity_a_id,
        c.entity_b_id,
        c.layer,
        c.band ?? '',
        c.book_a?.title ?? '',
        c.book_b?.title ?? '',
        c.book_a?.file_path ?? '',
        c.book_b?.file_path ?? '',
      ]
        .join(' ')
        .toLowerCase();
    const searched = candidates.filter((c) => hay(c).includes(q));
    return decided(searched);
  }, [candidates, deferredSearch, appliedSearch, decidedIds, skippedIds]);

  /**
   * Progressive mount: the first FIRST_PAINT_ROWS rows commit synchronously,
   * the rest arrive in a transition.
   *
   * MEASURED, like the `useDeferredValue` above it. Loading a 100-row page
   * rendered every row in ONE synchronous task, because the fetch resolving is
   * a plain setState outside any transition:
   *
   *   blocked main-thread time  106 ms
   *   longest single task       156 ms
   *
   * against a noise floor that produces no long task at all. The cost is close
   * to linear in the row count -- N=50 measured 87 ms and N=100 156 ms, i.e.
   * ~18 ms of fixed route/mount cost plus ~1.4 ms per row -- so it is the rows,
   * not the shell, and it grows with the page-size option the user picks.
   *
   * The proof that a transition is enough lives one interaction over: the
   * client-side search re-renders ~99 rows through `deferredSearch` and
   * measures ZERO tasks over 50 ms at N=100, because React yields between rows
   * in a transition instead of running the pass to completion.
   *
   * WHY A SYNCHRONOUS FIRST SLICE, rather than deferring the whole list. A bare
   * `useDeferredValue(filtered)` would return the PREVIOUS value -- the empty
   * array -- for the urgent render that follows the fetch, and `loading` is
   * already false by then. The spine renders `emptyMessage` when it gets no
   * rows, so that pass would COMMIT a frame reading "No duplicate candidates"
   * before the rows appeared. Mounting a first slice synchronously means the
   * reviewer never sees an empty state that is not true.
   *
   * SAFETY, and it is the same argument the `deferredSearch` note above makes.
   * `selectAllVisible` must never reach past what the reviewer can see, because
   * a merge cannot be undone. It reads `visible` -- and `visible` is what the
   * rows are rendered from, in the same pass. Capping it here therefore keeps
   * that invariant verbatim rather than reinterpreting it: during the mount
   * window "everything on screen" is the first slice, and select-all selects
   * exactly that. The shift-click anchor is an INDEX into `visible`, and the
   * cap only ever extends a PREFIX, so an index taken before the cap lifted
   * still points at the same row afterwards.
   */
  const [mountCap, setMountCap] = useState(FIRST_PAINT_ROWS);
  // Reset the cap during render rather than in an effect. An effect runs after
  // the render that used the stale cap, so a filter change would commit one
  // full-length pass -- exactly the task this is here to prevent -- before the
  // reset landed. This is React's documented "adjust state when a prop changes"
  // pattern: the extra render is discarded, never committed.
  const [capList, setCapList] = useState(filtered);
  if (capList !== filtered) {
    setCapList(filtered);
    setMountCap(FIRST_PAINT_ROWS);
  }

  useEffect(() => {
    if (mountCap >= filtered.length) return;
    // One transition to the full length, NOT a chunk-at-a-time loop. React
    // yields between rows inside a transition on its own, and every extra step
    // would be another `visible` identity -- which `toggleSelect` depends on,
    // so each one re-renders every already-mounted row.
    startTransition(() => setMountCap(filtered.length));
  }, [mountCap, filtered]);

  const visible = useMemo(
    () => (mountCap >= filtered.length ? filtered : filtered.slice(0, mountCap)),
    [filtered, mountCap]
  );

  /**
   * The focus pointer, clamped to what is actually on screen.
   *
   * `visible` shrinks the instant a decision is dispatched, which can leave the
   * stored index past the end. Clamping on READ rather than correcting it in an
   * effect matters twice over: an effect runs after the render that produced
   * the bad index, so there is one frame where `visible[focusedIndex]` is
   * undefined -- and the key handler reads exactly that as "no focused row",
   * turning every shortcut into a silent no-op. Deriving it means the
   * out-of-range value is never observable, and there is no cascading render.
   *
   * The raw state is left alone so j/k keep their own bounds arithmetic.
   */
  const focusedIndex = Math.min(focusedIndexState, Math.max(0, visible.length - 1));

  const totalPages = Math.max(1, Math.ceil(total / pageSize));

  const pendingTotal = useMemo(
    () => stats.filter((s) => s.status === 'pending').reduce((sum, s) => sum + s.count, 0),
    [stats]
  );

  const { countByLayer, layerTotal } = useMemo(() => {
    const counts = Object.fromEntries(DEDUP_LAYERS.map((l) => [l, 0])) as Record<
      DedupLayer,
      number
    >;
    let all = 0;
    for (const s of stats) {
      if (s.entity_type !== 'book') continue;
      if (filters.status !== '' && s.status !== filters.status) continue;
      all += s.count;
      const layer = parseDedupLayer(s.layer);
      if (layer) counts[layer] += s.count;
    }
    return { countByLayer: counts, layerTotal: all };
  }, [stats, filters.status]);

  const mergeAllFilteredDisabledReason = filters.bothUnmatched
    ? MERGE_ALL_BLOCKED_REASON
    : filters.status !== 'pending'
      ? SELECT_ALL_MATCHING_PENDING_ONLY_REASON
      : // The rows on screen must be the rows the SERVER selected before a bulk
        // merge can claim to match them. serverAnsweredTerm is the same guard the
        // local filter stands down on, reused so the two cannot disagree.
        !serverAnsweredTerm(appliedSearch, filters.search)
        ? MERGE_ALL_SEARCH_PENDING_REASON
        : // Mid-fetch the rows and total on screen answer the previous filter.
          loading
          ? BULK_LIST_LOADING_REASON
          : null;

  // One rule for both filter-scoped actions and for "Select all N matching".
  const selectAllMatchingDisabledReason = mergeAllFilteredDisabledReason;

  // -------------------------------------------------------------------------
  // Selection
  //
  // pageKeys is `visible`, not the whole fetched page, for the reason the
  // selectAllVisible note below gives: a reviewer must never select rows they
  // cannot see. During the progressive-mount window that is the first slice.
  //
  // The resetKey is every server-side filter plus the page size: any of them
  // changes what "all matching" means, so the selection is dropped during
  // render -- never left armed for one committed frame against the old filter.
  // -------------------------------------------------------------------------

  /**
   * The ONE payload both filter-scoped bulk actions send. Shared so
   * merge-all-filtered and dismiss-all-filtered cannot drift apart: a field one
   * sends and the other drops widens that action past the set on screen.
   */
  const bulkFilter = useMemo(
    (): api.BulkDedupCandidateFilter => ({
      entity_type: 'book',
      // Pending only: the server refuses anything else, and the guards above
      // refuse to dispatch under any other status.
      status: 'pending',
      // Filter parity with what is on screen. Omitting either of these
      // is what made this action merge the whole library.
      band: filters.band ?? undefined,
      // Without this the bulk actions would act on every layer while the
      // reviewer is looking at one -- the same failure `band` once caused.
      layer: filters.layer ?? undefined,
      entity_id: filters.entityId ?? undefined,
      // The SETTLED term -- the one the visible rows were fetched with.
      // Sending filters.search could transmit a term the reviewer typed
      // but has not seen results for.
      q: appliedSearch.trim() || undefined,
      // Skipped pairs are never part of "everything matching": the server
      // leaves them out of the count and the action alike.
      exclude_ids: skippedIds.size > 0 ? [...skippedIds].sort((x, y) => x - y) : undefined,
    }),
    [filters.band, filters.layer, filters.entityId, appliedSearch, skippedIds]
  );

  /**
   * The number a "merge/dismiss everything matching" confirmation shows and
   * then sends back as expected_total. Counted by the SERVER with the same
   * function the bulk endpoints re-evaluate (dead rows excluded), never taken
   * from the list's `total`, which is a paging hint: two different counts can
   * never agree, and every confirm used to come back as "the list changed".
   */
  const countMatching = useCallback(
    (signal?: AbortSignal) => api.countBulkDedupCandidates(bulkFilter, { signal }),
    [bulkFilter]
  );

  // The banner's and the bulk bar's "N matching" is the SERVER's count (the
  // number the confirm dialog shows and the bulk endpoints act on), fetched
  // only while the page is fully selected or all-matching is on. The list's
  // total stands in until it arrives (and if counting fails).
  const matchingCount = useServerMatchingCount(countMatching, candidates);

  const visibleIds = useMemo(() => visible.map((c) => c.id), [visible]);
  const selection = useRowSelection<number>({
    pageKeys: visibleIds,
    totalMatching: matchingCount.totalOr(total),
    resetKey: [
      filters.status,
      filters.layer ?? '',
      urlFilterKey,
      filters.bothUnmatched ? '1' : '0',
      debouncedSearch,
      String(pageSize),
    ].join('\u0000'),
    canSelectAllMatching: selectAllMatchingDisabledReason === null,
  });
  matchingCount.sync(selection.pageFullySelected || selection.allMatching);
  const selectedIds = selection.selected;

  // Components of what is ON SCREEN (`visible`), so a cluster card never holds a
  // pair the list is not showing; see dupesClusters.ts for the page boundary.
  const clusters = useMemo(
    () => (clusterView ? buildClusters(visible) : []),
    [clusterView, visible]
  );
  // The list's own filter, minus paging, entity_id and the row enrichment: what
  // "other pages" means is "pairs this same list would show on another page".
  const overflowParams = useMemo(
    (): Parameters<typeof api.getDedupCandidates>[0] => ({
      entity_type: 'book',
      status: filters.status || undefined,
      band: filters.band ?? undefined,
      layer: filters.layer ?? undefined,
      both_unmatched: filters.bothUnmatched || undefined,
      // The ?book= deep link scopes the list to one book, so the counts of
      // pairs "on other pages" are scoped to it too.
      entity_id: filters.entityId ?? undefined,
      q: appliedSearch.trim() || undefined,
    }),
    [
      filters.status,
      filters.band,
      filters.layer,
      filters.bothUnmatched,
      filters.entityId,
      appliedSearch,
    ]
  );
  const clusterOverflow = useClusterOverflow(
    active && clusterView && !bySeries,
    clusters,
    candidates,
    overflowParams,
    reloadToken
  );
  const {
    clear: clearSelectionState,
    toggle: toggleRow,
    togglePage,
    pageFullySelected,
  } = selection;

  // -------------------------------------------------------------------------
  // Filters and pagination
  //
  // Focus resets on any change that swaps the underlying rows. With server-side
  // pagination there is a window where `candidates` still holds the PREVIOUS
  // page while the new one is in flight; leaving focus where it was would point
  // `m` and `d` at a row from the page the reviewer just left.
  // -------------------------------------------------------------------------

  /**
   * Drops a selection that is about to stop being visible, and says so.
   *
   * Selection is keyed by candidate id, so it SURVIVES a page turn -- rows the
   * reviewer can no longer see stay armed for "Merge Selected", and a merge on
   * this lane cannot be undone. Clearing is the only safe answer; the toast
   * exists so the clear is not itself silent.
   *
   * The toast is raised OUTSIDE the state updater on purpose: React invokes
   * updaters twice under StrictMode, which would double every message.
   */
  const clearSelectionForNewRows = useCallback(
    (cause: 'page' | 'filter') => {
      // "All N matching" is defined by the filter, not by the rows on screen,
      // so a page turn leaves it intact: every row on the next page is part of
      // the same selection. A filter change redefines it and clears it.
      if (cause === 'page' && selection.allMatching) return;
      if (selection.selectedCount > 0) {
        toast(
          `Selection cleared — ${selection.selectedCount} pair(s) are no longer on screen.`,
          'info'
        );
      }
      clearSelectionState();
    },
    [selection.allMatching, selection.selectedCount, clearSelectionState, toast]
  );

  const setFilters = useCallback(
    (patch: Partial<LocalDupesFilters>) => {
      setFiltersState((prev) => ({ ...prev, ...patch }));
      // Search invalidates the page too, but on its DEBOUNCED value rather
      // than per keystroke -- that reset lives in the during-render block
      // above. Resetting here as well would clear the selection on every
      // character typed.
      const serverSide = Object.keys(patch).some((k) => k !== 'search');
      if (serverSide) {
        setPageState(1);
        clearSelectionForNewRows('filter');
      }
      setFocusedIndex(0);
    },
    [clearSelectionForNewRows]
  );

  const setPage = useCallback(
    (p: number) => {
      setPageState(p);
      clearSelectionForNewRows('page');
      setFocusedIndex(0);
    },
    [clearSelectionForNewRows]
  );

  const setPageSize = useCallback(
    (n: number) => {
      setPageSizeState(n);
      setPageState(1);
      clearSelectionForNewRows('filter');
      setFocusedIndex(0);
    },
    [clearSelectionForNewRows]
  );

  // A shift-click sets the range between the last-clicked row and this one to
  // the anchor's state (checks or unchecks a run) -- useRowSelection owns the
  // anchor, keyed by candidate id so a page turn cannot retarget it. `index`
  // is the spine's call shape and is not needed for that.
  const toggleSelect = useCallback(
    (id: number, _index?: number, shiftKey = false) => toggleRow(id, shiftKey),
    [toggleRow]
  );

  // `visible`, not the whole page: the client-side search narrows what is on
  // screen, and a select-all that reached past it would stage rows the reviewer
  // cannot see for a merge they cannot undo. The name says `visible` so the
  // shortcut's label has to as well. Selects only -- Shift+A never clears.
  const selectAllVisible = useCallback(() => {
    if (!pageFullySelected) togglePage();
  }, [pageFullySelected, togglePage]);

  const clearSelection = clearSelectionState;

  // The page's rows and the selection, read at dispatch time without making
  // `dispatch` / `setPairsSelected` depend on them: their identity must hold
  // still across a refetch or a tick for the memoized rows. Refreshed after
  // every commit, so a click always sees what is on screen.
  const visibleRef = useRef(visible);
  const selectedRef = useRef(selection);
  useEffect(() => {
    visibleRef.current = visible;
    selectedRef.current = selection;
  });
  const { replace: replaceSelection } = selection;
  const setPairsSelected = useCallback(
    (ids: readonly number[], on: boolean) => {
      const sel = selectedRef.current;
      // In all-matching mode every row on screen reads as selected while the
      // explicit set is empty, so the edit starts from the page itself.
      const base = new Set<number>(
        sel.allMatching ? visibleRef.current.map((c) => c.id) : sel.selected
      );
      for (const id of ids) {
        if (on) base.add(id);
        else base.delete(id);
      }
      replaceSelection(base);
    },
    [replaceSelection]
  );

  // -------------------------------------------------------------------------
  // Actions
  // -------------------------------------------------------------------------

  /** Suppress rows the moment their decision is dispatched -- see `decidedIds`. */
  const markDecided = useCallback((ids: number[]) => {
    setDecidedIds((prev) => {
      const next = new Set(prev);
      for (const id of ids) next.add(id);
      return next;
    });
  }, []);

  /**
   * Put rows back when their decision failed. Without this an optimistic
   * removal outlives the request that justified it: the merge did not happen,
   * the pair is still pending server-side, and the reviewer never sees it
   * again -- a silent drop out of the queue, which is worse than the error
   * toast they already got.
   */
  const unmarkDecided = useCallback((ids: number[]) => {
    setDecidedIds((prev) => {
      if (prev.size === 0) return prev;
      const next = new Set(prev);
      let changed = false;
      for (const id of ids) changed = next.delete(id) || changed;
      return changed ? next : prev;
    });
  }, []);

  /**
   * Sequential rather than concurrent, carried over deliberately. Each merge
   * rewrites book rows on the server, and firing a selection's worth at once
   * lets two merges touch the same book. The loop is slower and correct.
   */
  const runSequential = useCallback(
    async (ids: number[], op: (id: number) => Promise<void>, verb: string) => {
      setBusy(true);
      markDecided(ids);
      let done = 0;
      const failedIds: number[] = [];
      for (const id of ids) {
        try {
          await op(id);
          done++;
        } catch {
          failedIds.push(id);
        }
      }
      if (failedIds.length > 0) unmarkDecided(failedIds);
      setBusy(false);
      toast(
        failedIds.length === 0
          ? `${verb} ${done} candidate${done === 1 ? '' : 's'}`
          : `${verb} ${done}, failed ${failedIds.length}`,
        failedIds.length === 0 ? 'success' : 'warning'
      );
      clearSelection();
      refresh();
    },
    [toast, clearSelection, refresh, markDecided, unmarkDecided]
  );

  /**
   * Follows a merge run (books.dedup.candidate-merge) to its end. The merge
   * routes answer at once with the run; the run merges, clears the caches and
   * reads every merged-away book back. The reviewer hears that it started, then
   * its counts, each with a link to the run in Activity. Pairs the run did not
   * merge come back into the list; the refetch drops the ones that went.
   */
  const followMergeJob = useCallback(
    (start: api.MergeJobStart, pairIds: number[]) => {
      const id = start.operation_id;
      const view = {
        label: 'View',
        onClick: () => window.location.assign(activityOpPath(id)),
      };
      toast('Merge started. It runs as a job: see Activity for its progress.', 'info', view);
      void api
        .awaitMergeJob(id)
        .then((end) => {
          const plan = describeMergeJob(end);
          if (!end.result || end.status !== 'completed') {
            unmarkDecided(pairIds);
          } else {
            const notMerged = (end.result.failures ?? [])
              .map((f) => f.candidate_id)
              .filter((n): n is number => typeof n === 'number' && pairIds.includes(n));
            if (notMerged.length > 0) unmarkDecided(notMerged);
          }
          refresh();
          toast(plan.message, plan.severity, view);
        })
        .catch((err: unknown) => {
          refresh();
          toast(
            `Lost track of the merge (${err instanceof Error ? err.message : 'unknown error'}). It may still be running; see Activity.`,
            'warning',
            view
          );
        });
    },
    [toast, refresh, unmarkDecided]
  );

  /**
   * One cluster verb: one request over a cluster's BOOK ids.
   *
   * The pairs the verb acts on (`pairIds`) are suppressed the moment it is
   * dispatched, for the reason `decidedIds` exists: a second click on
   * the same card before the refetch lands would otherwise link the same books
   * twice. They are put back if the request fails.
   *
   * The refetch is requested BEFORE the outcome is reported, and the report is a
   * toast, which the refetch cannot clear. The tab this replaces parked its
   * partial-failure report in the same `error` slot the refetch resets, so a
   * partly-failed bulk merge reported success by erasure; reporting through the
   * toast keeps the failure on screen however the refetch lands.
   */
  const runCluster = useCallback(
    async (
      pairIds: number[],
      failure: string,
      // quiet: the request started a merge run, whose own follower reports.
      op: (expectedPairs: number) => Promise<{ message: string; ok: boolean; quiet?: boolean }>
    ) => {
      markDecided(pairIds);
      setBusy(true);
      let outcome: { message: string; ok: boolean; quiet?: boolean };
      try {
        outcome = await op(pairIds.length);
      } catch (err) {
        outcome = { message: err instanceof Error ? err.message : failure, ok: false };
      } finally {
        setBusy(false);
      }
      // A refused or partly-applied request leaves its pairs pending
      // server-side; only the refetch can say which, so they come back here and
      // the refetch drops the ones that really went.
      if (!outcome.ok) unmarkDecided(pairIds);
      clearSelection();
      refresh();
      if (!outcome.quiet) toast(outcome.message, outcome.ok ? 'success' : 'warning');
    },
    [markDecided, unmarkDecided, clearSelection, refresh, toast]
  );

  /** A bulk action's error: a moved filter refreshes and asks to re-confirm. */
  const bulkFailure = useCallback(
    (err: unknown, fallback: string) => {
      const moved = api.filterChangedOf(err);
      if (moved) {
        toast(filterChangedMessage(moved.matched), 'warning');
        refresh();
        return;
      }
      toast(err instanceof Error ? err.message : fallback, 'error');
    },
    [toast, refresh]
  );

  const dispatch = useCallback(
    (action: DupesAction) => {
      switch (action.type) {
        case 'merge':
          // Before the await, not after: the whole point is that the row is
          // gone by the time the next keystroke is read.
          markDecided([action.id]);
          void (async () => {
            setBusy(true);
            try {
              const start = await api.linkDedupCandidate(action.id, action.keepId);
              if (start) {
                followMergeJob(start, [action.id]);
              } else {
                toast('Merged', 'success');
                refresh();
              }
            } catch (err) {
              unmarkDecided([action.id]);
              toast(err instanceof Error ? err.message : 'Merge failed', 'error');
            } finally {
              setBusy(false);
            }
          })();
          return;

        case 'skipPair': {
          const id = action.id;
          setSkippedIds((prev) => (prev.has(id) ? prev : new Set(prev).add(id)));
          // Out of an explicit selection too, so "Merge selected" cannot take
          // it. In all-matching mode the selection is the filter, and
          // exclude_ids already leaves it out.
          if (!selectedRef.current.allMatching) setPairsSelected([id], false);
          return;
        }

        case 'unskipAllPairs':
          setSkippedIds((prev) => (prev.size === 0 ? prev : new Set()));
          return;

        case 'dismiss':
          markDecided([action.id]);
          void (async () => {
            setBusy(true);
            try {
              await api.rejectDedupCandidate(action.id);
              toast('Dismissed', 'success');
              refresh();
            } catch (err) {
              unmarkDecided([action.id]);
              toast(err instanceof Error ? err.message : 'Dismiss failed', 'error');
            } finally {
              setBusy(false);
            }
          })();
          return;

        case 'mergeSelected':
          if (action.ids.length === 0) return;
          // One run for the whole selection; the server merges the pairs one
          // after another, for the reason runSequential gives.
          markDecided(action.ids);
          void (async () => {
            setBusy(true);
            try {
              const r = await api.linkDedupCandidates(action.ids);
              if (isMergeJobStart(r)) {
                followMergeJob(r, action.ids);
              } else {
                const plan = describeMergeJob({ operationId: '', status: 'completed', result: r });
                const notMerged = (r.failures ?? [])
                  .map((f) => f.candidate_id)
                  .filter((n): n is number => typeof n === 'number');
                if (notMerged.length > 0) unmarkDecided(notMerged);
                toast(plan.message, plan.severity);
                refresh();
              }
              clearSelection();
            } catch (err) {
              unmarkDecided(action.ids);
              toast(err instanceof Error ? err.message : 'Merge failed', 'error');
            } finally {
              setBusy(false);
            }
          })();
          return;

        case 'dismissSelected':
          if (action.ids.length === 0) return;
          void runSequential(action.ids, (id) => api.rejectDedupCandidate(id), 'Dismissed');
          return;

        case 'linkCluster': {
          // Two books is the smallest cluster; the endpoint refuses fewer, and a
          // card cannot produce fewer, so this is the invariant, not the UI.
          if (action.ids.length < 2) return;
          // The pairs on screen among these books are all suppressed while the
          // request runs, but the server marks only PENDING ones merged, so
          // that is what the outcome is compared against: under the "All"
          // status filter a decided pair in the cluster is not a failure.
          const linkPairIds = pairIdsWithin(visibleRef.current, action.ids);
          const expectedPending = visibleRef.current.filter(
            (c) => linkPairIds.includes(c.id) && c.status === 'pending'
          ).length;
          void runCluster(linkPairIds, 'Link cluster failed', async () => {
            const expectedPairs = expectedPending;
            const r = await api.linkDedupCluster(action.ids, action.primaryId);
            if (isMergeJobStart(r)) {
              followMergeJob(r, linkPairIds);
              return { message: 'Merge started for the cluster', ok: true, quiet: true };
            }
            const failed = (r.failed_candidate_ids ?? []).length;
            // The server links the books first and then marks the pairs; what
            // it reports is the pairs it could not mark (they still read
            // pending), or that it could not list them at all. Fewer pairs
            // marked than the card showed is the same trouble from the
            // other side: the card's pairs are a subset of what it marks.
            if (failed > 0 || r.candidates_error || r.candidates_updated < expectedPairs) {
              const unmarked = failed || Math.max(0, expectedPairs - r.candidates_updated);
              return {
                message:
                  `Linked ${r.merged_books} books, but ${unmarked || 'some'} pair(s) could not be ` +
                  `marked merged and still read pending` +
                  (r.candidates_error ? ` (${r.candidates_error})` : ''),
                ok: false,
              };
            }
            return {
              message: `Linked ${r.merged_books} books into one group (${r.candidates_updated} pair(s) marked merged)`,
              ok: true,
            };
          });
          return;
        }

        case 'rejectCluster':
          if (action.ids.length < 2 || action.candidateIds.length === 0) return;
          // Exactly the pairs the reviewer confirmed: the server dismisses these
          // and no others, so pairs the current filter hides survive.
          void runCluster(action.candidateIds, 'Reject cluster failed', async () => {
            const r = await api.rejectDedupCluster(action.ids, action.candidateIds);
            const failed = (r.failed_candidate_ids ?? []).length;
            const skipped = (r.skipped_candidate_ids ?? []).length;
            if (failed > 0 || skipped > 0 || r.dismissed < action.candidateIds.length) {
              return {
                message:
                  `Rejected ${r.dismissed} of ${action.candidateIds.length} pair(s)` +
                  (failed > 0 ? `; ${failed} could not be written` : '') +
                  (skipped > 0 ? `; ${skipped} were no longer pending in this cluster` : ''),
                ok: false,
              };
            }
            return { message: `Rejected cluster: ${r.dismissed} pair(s) dismissed`, ok: true };
          });
          return;

        case 'removeFromCluster':
          if (action.removeIds.length === 0) return;
          void runCluster([], 'Remove from cluster failed', async () => {
            const r = await api.removeFromDedupCluster(action.ids, action.removeIds);
            const failed = (r.failed_candidate_ids ?? []).length;
            return failed > 0
              ? {
                  message: `Removed from the cluster, but ${failed} pair(s) could not be dismissed (${r.dismissed} were)`,
                  ok: false,
                }
              : {
                  message: `Removed ${r.removed} book(s) from the cluster (${r.dismissed} pair(s) dismissed)`,
                  ok: true,
                };
          });
          return;

        case 'mergeAllFiltered':
        case 'keepAAllFiltered':
        case 'keepBAllFiltered': {
          // keepA/keepB are the same endpoint as mergeAllFiltered with an
          // explicit side, so they share its guard and its expected_total check.
          // Side A is the older record (smaller ULID, embedding_store.go).
          const keepSide =
            action.type === 'keepAAllFiltered'
              ? ('a' as const)
              : action.type === 'keepBAllFiltered'
                ? ('b' as const)
                : undefined;
          // The guard lives HERE, not only on the button. A disabled control is
          // a UI affordance; this is the invariant. Anything that can dispatch
          // -- a command menu, a shortcut, a future keybinding -- has to hit the
          // same refusal, because the cost of getting it wrong is an
          // irreversible merge of pairs the reviewer never saw.
          if (mergeAllFilteredDisabledReason) {
            toast(mergeAllFilteredDisabledReason, 'warning');
            return;
          }
          void (async () => {
            setBusy(true);
            try {
              const result = await api.bulkLinkDedupCandidates({
                ...bulkFilter,
                ...(keepSide ? { keep_side: keepSide } : {}),
                // The count the reviewer confirmed: 409 if the filter moved.
                expected_total: action.expectedTotal,
              });
              if (isMergeJobStart(result)) {
                followMergeJob(result, []);
                clearSelection();
                refresh();
                return;
              }
              toast(
                `Bulk merge: ${result.merged} merged, ${result.failed} failed of ${result.attempted}`,
                result.failed === 0 ? 'success' : 'warning'
              );
              clearSelection();
              refresh();
            } catch (err) {
              bulkFailure(err, 'Bulk merge failed');
            } finally {
              setBusy(false);
            }
          })();
          return;
        }

        case 'dismissAllFiltered':
          // Same rule as mergeAllFiltered: the guard is the invariant, the
          // button state is only an affordance. Stricter, because bulk-reject
          // acts on pending pairs only.
          if (selectAllMatchingDisabledReason) {
            toast(selectAllMatchingDisabledReason, 'warning');
            return;
          }
          void (async () => {
            setBusy(true);
            try {
              const result = await api.bulkRejectDedupCandidates({
                ...bulkFilter,
                expected_total: action.expectedTotal,
              });
              const ids = result.rejected_ids ?? [];
              const message = `Bulk dismiss: ${result.rejected} dismissed, ${result.failed} failed of ${result.attempted}`;
              const severity = result.failed === 0 ? 'success' : 'warning';
              if (ids.length === 0) {
                toast(message, severity);
              } else {
                // Undo by id: the server puts exactly these rows back to
                // pending, refusing any someone has re-decided since.
                toast(message, severity, {
                  label: 'Undo',
                  onClick: () => {
                    void api
                      .revertBulkRejectDedupCandidates(ids)
                      .then((r) => {
                        toast(
                          `Undo: ${r.reverted} back to pending${r.failed > 0 ? `, ${r.failed} changed since and left alone` : ''}`,
                          r.failed === 0 ? 'success' : 'warning'
                        );
                        refresh();
                      })
                      .catch((e: unknown) =>
                        toast(e instanceof Error ? e.message : 'Undo failed', 'error')
                      );
                  },
                });
              }
              clearSelection();
              refresh();
            } catch (err) {
              bulkFailure(err, 'Bulk dismiss failed');
            } finally {
              setBusy(false);
            }
          })();
          return;
      }
    },
    [
      markDecided,
      unmarkDecided,
      toast,
      refresh,
      runSequential,
      runCluster,
      followMergeJob,
      clearSelection,
      mergeAllFilteredDisabledReason,
      selectAllMatchingDisabledReason,
      bulkFailure,
      // The bulk payload (status, band, entity, SETTLED search). Named
      // explicitly rather than reached through the disabled reasons: a stale
      // value here means the bulk action omits `q` and covers the whole queue.
      bulkFilter,
      setPairsSelected,
    ]
  );

  // -------------------------------------------------------------------------
  // Keyboard
  //
  // Lives in the hook rather than the view because every shortcut mutates state
  // that lives here, and because a window listener that outlives the lane is a
  // real bug: `j` would move a focus ring nobody can see.
  // -------------------------------------------------------------------------

  useEffect(() => {
    if (!active) return;

    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === '?' && shortcutHelpOpen) {
        event.preventDefault();
        setShortcutHelpOpen(false);
        return;
      }

      // Escape runs BEFORE the suppression guard. MUI gives the compare
      // drawer's paper role="dialog" and moves focus into it, so guarding
      // Escape would suppress the one shortcut whose entire job is closing
      // that drawer.
      if (event.key === 'Escape') {
        if (drawerCandidateId !== null) {
          event.preventDefault();
          setDrawerCandidateId(null);
        }
        return;
      }

      if (isKeyboardShortcutSuppressed()) return;

      if (event.key === '?') {
        event.preventDefault();
        setShortcutHelpOpen(!shortcutHelpOpen);
        return;
      }

      // In the Clusters view nothing shows a focus ring, so j/k/s/Enter/d/a/b/m
      // would act on a pair the reviewer cannot see -- and d/a/b/m merge or
      // dismiss it. Only Shift+A (select what is on screen, which the header
      // checkbox does too) stays.
      if (clusterView && event.key !== 'A') return;

      if (visible.length === 0) return;
      const focused = visible[focusedIndex];
      if (!focused) return;

      switch (event.key) {
        case 'j':
          event.preventDefault();
          setFocusedIndex(Math.min(focusedIndex + 1, visible.length - 1));
          return;
        case 'k':
          event.preventDefault();
          setFocusedIndex(Math.max(focusedIndex - 1, 0));
          return;
        case 's':
          event.preventDefault();
          toggleSelect(focused.id);
          return;
        case 'A':
          if (event.shiftKey) {
            event.preventDefault();
            selectAllVisible();
          }
          return;
        case 'Enter':
          event.preventDefault();
          setDrawerCandidateId(focused.id);
          return;
        case 'd':
          if (focused.status !== 'pending') return;
          event.preventDefault();
          dispatch({ lane: 'dupes', type: 'dismiss', id: focused.id });
          return;
        case 'x':
          event.preventDefault();
          dispatch({ lane: 'dupes', type: 'skipPair', id: focused.id });
          return;
        case 'a':
        case 'b': {
          if (focused.status !== 'pending') return;
          event.preventDefault();
          // Explicit keep-side, as opposed to `m`, which follows the
          // recommendation and refuses when there is none. These exist
          // because disagreeing with the recommendation is the case that costs
          // a mouse trip today: `recommendedKeepSide` returns null on a tie and
          // renders no chip at all, so on exactly the pairs where the reviewer
          // has to think, `m` is the shortcut that tells them the least.
          //
          // Lowercase only. Shift+A is select-all and arrives as key 'A', so
          // the two never collide.
          dispatch({
            lane: 'dupes',
            type: 'merge',
            id: focused.id,
            keepId: event.key === 'a' ? focused.entity_a_id : focused.entity_b_id,
          });
          return;
        }
        case 'm': {
          if (focused.status !== 'pending') return;
          event.preventDefault();
          // Shared with the recommended-keep chip so the two cannot disagree
          // about which book survives -- see ./keepDecision. No pick (a held
          // pair) means the reviewer chooses: say why instead of keeping A.
          const rec = keepIdForMerge(focused);
          if (!rec) {
            toast(
              `No recommended side to keep. Press a or b. ${keepWhy(focused)}`.trim(),
              'warning'
            );
            return;
          }
          dispatch({ lane: 'dupes', type: 'merge', id: focused.id, keepId: rec.keepId });
          return;
        }
      }
    };

    window.addEventListener('keydown', handleKeyDown);
    return () => window.removeEventListener('keydown', handleKeyDown);
  }, [
    active,
    clusterView,
    visible,
    focusedIndex,
    drawerCandidateId,
    shortcutHelpOpen,
    dispatch,
    toggleSelect,
    selectAllVisible,
    toast,
  ]);

  return {
    loading,
    error,
    candidates: visible,
    total,
    page,
    totalPages,
    pageSize,
    setPage,
    setPageSize,
    filters,
    appliedSearch,
    setFilters,
    pendingTotal,
    countByLayer,
    layerTotal,
    selectedIds,
    selection,
    selectAllMatchingDisabledReason,
    countMatching,
    matchingCount: matchingCount.count,
    toggleSelect,
    selectAllVisible,
    clearSelection,
    focusedIndex,
    setFocusedIndex,
    drawerCandidateId,
    setDrawerCandidateId,
    drawerTab,
    setDrawerTab,
    openDrawer,
    shortcutHelpOpen,
    setShortcutHelpOpen,
    busy,
    mergeAllFilteredDisabledReason,
    clusters,
    clusterOverflow,
    bySeries,
    setBySeries,
    series,
    setPairsSelected,
    skippedCount: skippedIds.size,
    verbs: dupesLane.verbs,
    dispatch,
    refresh,
  };
}

/**
 * Whether a keystroke should be treated as typing rather than a shortcut.
 *
 * Load-bearing in the workspace in a way it was not in the standalone tab: the
 * queue rail is full of text fields, and without this every search box would
 * merge a candidate the moment someone typed "m".
 */
export function isKeyboardShortcutSuppressed(): boolean {
  const active = document.activeElement;
  if (!active) return false;
  const tag = active.tagName.toLowerCase();
  if (tag === 'input' || tag === 'textarea' || tag === 'select') return true;
  const el = active as HTMLElement;
  if (el.isContentEditable) return true;
  // MUI renders modals as div[role="dialog"], not native <dialog>. A Select's
  // menu and a Menu are not dialogs: focus sits in a [role="listbox"] / [role="menu"]
  // inside a Popover, and anything under a MUI modal root (a Popover, a Menu, a
  // Drawer) is in front of the list, so `m` there must not act on a card behind it.
  // (Found on the Series sub-view's "Groups per page" menu; the Authors handler and
  // the Dupes one share this guard and had the same gap.)
  return Boolean(el.closest('[role="dialog"], [role="listbox"], [role="menu"], .MuiModal-root'));
}

/** Rendered by the shortcut help overlay. Kept beside the handler that implements them. */
export const DEDUP_SHORTCUTS = [
  { keys: 'j / k', action: 'Move to next / previous row' },
  { keys: 'm', action: 'Merge, keeping the recommended side (chapters first; refuses when held)' },
  { keys: 'a', action: 'Merge, keeping A -- regardless of the recommendation' },
  { keys: 'b', action: 'Merge, keeping B -- regardless of the recommendation' },
  { keys: 'x', action: 'Skip for now (hidden and left out of bulk merges until Show skipped)' },
  { keys: 'd', action: 'Dismiss the focused candidate' },
  { keys: 's', action: 'Select / deselect the focused row' },
  { keys: 'Enter', action: 'Open the compare drawer for the focused row' },
  { keys: 'Esc', action: 'Close the compare drawer' },
  { keys: 'Shift+A', action: 'Select all rows shown (the search narrows this)' },
  { keys: '?', action: 'Toggle this shortcut help' },
];
