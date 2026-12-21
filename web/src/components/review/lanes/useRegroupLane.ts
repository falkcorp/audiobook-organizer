// file: web/src/components/review/lanes/useRegroupLane.ts
// guid: 3f8b2c07-9d41-4e56-b8a3-1c7e05d9a264

/**
 * The regroup lane's data layer.
 *
 * Shaped like useDupesLane (own fetch, own AbortController, `active` gating) and
 * deliberately NOT like the page it replaces, which read its rows from the
 * globally polled useReviewStore.
 *
 * That store stays. `ReviewBanner`, `Sidebar` and `App.tsx` all read its `count`,
 * and `App.tsx` owns its polling, so deleting it at Phase 7 would silently kill
 * the sidebar badge. What moves here is `items` / `itemsLoading` / `loadItems`,
 * which had exactly one consumer and were lane-private state living in a global
 * store by accident of history.
 *
 * The deciding reason is gating: a lane whose rows live in a globally polled
 * store cannot be switched off when the reviewer moves to another lane, because
 * the store has no notion of who is looking.
 *
 * See docs/port-inventory-regroup.md for the three defects this port fixes
 * rather than carries.
 *
 * ---------------------------------------------------------------------------
 * FILTERING: TWO DIMENSIONS SERVER-SIDE, ONE CLIENT-SIDE — AND WHY THAT SPLIT
 * ---------------------------------------------------------------------------
 *
 * `kind` is pushed to the SERVER. It is the only one of the three that can be,
 * and it is the only one that changes which rows exist rather than which of the
 * fetched rows are shown. That matters here more than it reads: the fetch is
 * capped at REGROUP_FETCH_LIMIT, so an unfiltered load of a queue holding 730
 * items across kinds spends its whole budget on a mixture. Asking the server for
 * one kind spends all 500 on the kind the reviewer is actually working.
 *
 * `search` is pushed down TOO, and also runs on the client. That is not
 * redundancy -- the two layers cover different failures:
 *
 *   - The SERVER decides which rows exist. Before this, the box searched the 500
 *     rows that happened to load: on production 2026-09-01, regroup.ambiguous
 *     held 714 pending holds, so 214 of them could not be found by typing, and
 *     setting the kind dropdown did not help because they were all one kind.
 *   - The CLIENT decides which loaded rows are shown, from the moment the
 *     debounce fires until the response lands. It is keyed on the DEBOUNCED
 *     term, so it does not narrow per keystroke -- it removes the round trip
 *     from the felt latency, not the debounce.
 *
 * They are not identical predicates and are not meant to be. The client also
 * matches labelForKind(kind), which the server has no counterpart for (see
 * reviewSearchMatches in review_store.go for why that table is deliberately not
 * duplicated into Go). The client is therefore a view over a set the server has
 * already chosen, which is exactly what `visible` vs `total` below expresses.
 *
 * `sortBy` is still CLIENT-side, because the endpoint offers only newest-first.
 * That makes it narrower than it looks: it orders the loaded page, not the
 * queue. `truncated` below is what keeps that honest.
 *
 * ---------------------------------------------------------------------------
 * THREE COUNTS, THREE MEANINGS — DO NOT COLLAPSE THEM
 * ---------------------------------------------------------------------------
 *
 *   queueTotal    every pending hold, all kinds        (polled /review/count)
 *   total         pending holds matching the FETCH     (kind-scoped when filtering)
 *   loaded        rows this lane actually holds        (<= REGROUP_FETCH_LIMIT)
 *   visible       rows left after the search box       (<= loaded)
 *
 * The trap is `total`: the server applies `kind` before taking the length (see
 * getReviewItems' doc comment), so under a kind filter it is that kind's count
 * and NOT the queue's. Rendering it as "N pending" beside a kind selector would
 * understate the queue by everything the other kinds hold.
 *
 * The second trap is truncation. `truncated` is derived from `loaded` against
 * the server's count and NEVER from `visible`: a search that hides rows is the
 * reviewer narrowing their own view, while truncation is the lane failing to
 * load rows that exist. Feeding the search count into `truncated` would raise a
 * "your view is partial" warning on every keystroke and thereby make the one
 * warning that means something unreadable.
 */

import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { serverAnsweredTerm, useDebouncedSearch } from '@mediacore/ui-kit';
import * as api from '../../../services/api';
import type {
  ReviewBulkFail,
  ReviewBulkNote,
  ReviewBulkSkip,
  ReviewItem,
  ReviewItemsPage,
} from '../../../services/api';
import { useReviewStore } from '../../../stores/useReviewStore';
import { labelForKind } from '../../../lib/reviewKinds';
import { defaultActionFor, parsePayload } from '../../../lib/reviewPayload';
import type { ReviewPayload } from '../../../lib/reviewPayload';

type Toast = (message: string, severity?: 'success' | 'error' | 'warning' | 'info') => void;

/**
 * How many holds the lane loads. The source used the same number.
 *
 * It is a real ceiling, not a formality: production currently holds 730 pending
 * items, 714 of them one kind. Everything below that reports a loaded count
 * separately from the true count precisely because those two numbers differ.
 *
 * 🔴 The kind filter RAISES this ceiling's usefulness; it does not remove it. A
 * kind holding 714 still truncates at 500 — what changes is that all 500 are now
 * that kind instead of ~484 of it plus 16 of something else. Paging past the cap
 * needs `offset`, which the client already supports and this lane does not use.
 */
export const REGROUP_FETCH_LIMIT = 500;

/**
 * How long the lane waits after the last keystroke before searching.
 *
 * Two reasons now, where there used to be one. The original: the work between a
 * keystroke and a frame — every character re-filters up to REGROUP_FETCH_LIMIT
 * rows and re-renders every bucket beneath them, and doing that per keystroke is
 * what makes a text box feel broken. The second, since the term is pushed down:
 * this gates a NETWORK REQUEST, so an undebounced box would issue one per
 * character and leave the ordering guard to sort out the pile.
 */
export const REGROUP_SEARCH_DEBOUNCE_MS = 250;

/**
 * Deadline on the lane's own fetch.
 *
 * apiFetch defaults to NO timeout on purpose (scans and compactions legitimately
 * run for minutes), so a lane that wants one asks. This one wants one: a review
 * queue read is a bounded key scan, and without a deadline a server that never
 * answers leaves a spinner turning forever with nothing to tell the reviewer.
 */
export const REGROUP_FETCH_TIMEOUT_MS = 30_000;

/** How the visible holds are ordered. */
export type RegroupSort = 'kind' | 'newest' | 'oldest';

export const REGROUP_SORTS: { value: RegroupSort; label: string }[] = [
  { value: 'kind', label: 'Kind (A–Z)' },
  { value: 'newest', label: 'Newest first' },
  { value: 'oldest', label: 'Oldest first' },
];

export interface RegroupFilters {
  /**
   * Server-side. Empty string means every kind.
   */
  kind: string;
  /**
   * Server-side too, as of the `q` parameter — so an empty result now means
   * "not in the queue" rather than "not on this page", and `total` counts
   * matches.
   *
   * Debounced by REGROUP_SEARCH_DEBOUNCE_MS before it is sent; the raw value
   * stays here so the text field never lags the typist. A local pass over the
   * already-loaded rows covers that debounce window and then stands down — see
   * the `visible` derivation for why it must not keep running.
   */
  search: string;
  sortBy: RegroupSort;
}

export const REGROUP_INITIAL_FILTERS: RegroupFilters = {
  kind: '',
  search: '',
  sortBy: 'kind',
};

/** One selectable kind, with the server's pending count for it. */
export interface RegroupKindOption {
  kind: string;
  label: string;
  count: number;
}

export interface RegroupBucket {
  kind: string;
  label: string;
  /** The holds VISIBLE for this kind — loaded, then narrowed by the search. */
  items: ReviewItem[];
  /**
   * Holds LOADED for this kind, before the search box touched them.
   *
   * Separate from `items.length` so the truncation warning and the bulk-scope
   * numbers keep meaning "what the lane fetched" while a search is active.
   */
  loadedForKind: number;
  /**
   * Every pending hold of this kind on the server, from the polled count.
   *
   * Separate from `loadedForKind` because they genuinely differ, and the gap is
   * the whole point: "Approve all" is kind-scoped server-side, so it acts on
   * this number, not on the one the reviewer scrolled through.
   */
  totalForKind: number;
  /** True when the server holds more of this kind than the lane loaded. */
  truncated: boolean;
  /** Loaded holds of this kind the search box is currently hiding. */
  hiddenBySearch: number;
}

export interface RegroupLane {
  loading: boolean;
  error: string | null;

  buckets: RegroupBucket[];
  /**
   * Pending holds matching the CURRENT FETCH, per the server.
   *
   * 🔴 Kind-scoped when `filters.kind` is set. For the whole queue use
   * `queueTotal`.
   */
  total: number;
  /**
   * Pending holds across every kind, per the polled /review/count.
   *
   * 🔴 `null` when that number is genuinely not known — the count poll is a
   * SECOND request that swallows its own failure, so under a kind filter it can
   * be absent while rows are on screen. Rendering its zero would have put
   * "0 pending" beside "16 in Multi-disc groups"; a lane with two contradicting
   * numbers is worse than a lane with one. Callers must render the absence, not
   * substitute a number they do not have.
   */
  queueTotal: number | null;
  /**
   * Holds held by an apply claim, per the polled /review/count: an apply running
   * now, one that ran but could not be recorded, or one a server restart
   * interrupted. They are in no pending list, so the lane surfaces the number.
   */
  applyingTotal: number;
  /**
   * Holds whose interrupted apply an operator abandoned (status needs_attention),
   * per the polled /review/count. Also in no pending list.
   */
  needsAttentionTotal: number;
  /** Holds actually loaded, across every loaded kind. */
  loaded: number;
  /** Loaded holds still visible after the search box. */
  visible: number;
  /**
   * True when "Oldest first" is ordering a page that cannot answer it.
   *
   * 🔴 The store sorts `CreatedAt DESC, ID DESC` and slices AFTERWARDS
   * (`ListReviewItems`), so a short page is the NEWEST rows of the matching
   * set. The cut is made along the very axis this control re-orders. Sorting
   * that page ascending therefore puts the oldest of the newest N on top while
   * the genuinely oldest holds were never fetched at all — an answer that looks
   * authoritative and is wrong. "Newest first" over the same page is not
   * affected: the newest N sorted newest-first really are the newest holds.
   */
  oldestSortIsPartial: boolean;

  filters: RegroupFilters;
  setFilters: (patch: Partial<RegroupFilters>) => void;
  clearFilters: () => void;
  /** True when a kind or a search is narrowing the view. Sort alone is not a filter. */
  filtersActive: boolean;
  /** Every kind the SERVER has pending, not merely the ones that fit in this page. */
  kindOptions: RegroupKindOption[];

  /** Resolves what Approve will send for one hold. */
  actionFor: (item: ReviewItem) => string;
  /** The row's parsed payload, from the lane's one-parse-per-row index. Row
   *  renderers MUST use this rather than calling parsePayload themselves. */
  payloadFor: (item: ReviewItem) => ReviewPayload | null;
  setAction: (id: string, value: string) => void;

  isItemBusy: (id: string) => boolean;
  isKindBusy: (kind: string) => boolean;

  approveItem: (item: ReviewItem) => void;
  rejectItem: (item: ReviewItem) => void;
  bulkAction: (kind: string, action: 'approve' | 'reject') => void;

  /**
   * Skip for now (the owner, 2026-12-21: skip some so the rest can be applied).
   * The hold leaves the list and every "Approve all" / "Reject all" for the rest
   * of the session; nothing is written. `unskipAll` brings them back.
   */
  skipItem: (item: ReviewItem) => void;
  unskipAll: () => void;
  skippedCount: number;

  /**
   * Skips from the last bulk action, keyed BY KIND.
   *
   * The source held a single `{kind, skipped}` and overwrote it on every bulk
   * call, so acting on a second bucket erased the first bucket's report while
   * those holds were still sitting there undecided. Nothing was destroyed, but
   * the one message telling the reviewer what still needed them vanished.
   */
  skipsByKind: Record<string, ReviewBulkSkip[]>;
  /** Items the last bulk action FAILED on (apply errored; they keep their status and
   *  stay in the list), keyed by kind. Reported next to the skips so they outlive
   *  the toast. */
  failedByKind: Record<string, ReviewBulkFail[]>;
  /** Items whose apply SUCCEEDED but whose status write failed. They are held
   *  "applying" (not in the list); approving one again records it. */
  unrecordedByKind: Record<string, ReviewBulkFail[]>;
  /** Items that APPLIED but came back with a note to read (a combine that left a file
   *  unattached, for example), keyed by kind. The apply ran; this is what a reviewer
   *  should check afterwards. */
  notesByKind: Record<string, ReviewBulkNote[]>;
  /** Clears the kind's whole report: skips, failures, unrecorded applies and notes. */
  dismissSkips: (kind: string) => void;

  refresh: () => void;
}

/**
 * searchTextFor flattens one hold into the string the search box matches.
 *
 * Built once per loaded page rather than per keystroke: the payload is a JSON
 * STRING on the wire, and re-parsing 500 of them on every character typed is the
 * difference between a responsive box and a janky one.
 *
 * 🔴 THERE IS NO AUTHOR HERE, and none is invented. A ReviewItem carries no
 * author field; the member books that do carry one are fetched lazily, per row,
 * only when a reviewer expands it (MemberFilesDetail). Matching on an author the
 * lane has not loaded would silently mean "matches the rows you already opened",
 * which is worse than not offering it. What IS matched: the summary, the folder
 * path (both the item's own `folder_ref` and the payload's `folder`), the
 * proposed title, the member file paths, the dedup key, the id, and the kind's
 * human label.
 */
export function searchTextFor(item: ReviewItem, parsed?: ReviewPayload | null): string {
  // Takes the parsed payload when the caller already has one. The lane parses
  // each row exactly once into payloadIndex and passes it in; the parameter is
  // optional only so the exported helper stays usable on its own in tests.
  const payload = parsed !== undefined ? parsed : parsePayload(item.payload);
  const parts: (string | undefined)[] = [
    item.summary,
    item.folder_ref,
    item.dedup_key,
    item.id,
    labelForKind(item.kind),
    item.kind,
    payload?.folder,
    payload?.survivorTitle,
    payload?.derived_title,
    payload?.title,
  ];
  if (Array.isArray(payload?.files)) {
    for (const f of payload.files) {
      if (typeof f === 'string') parts.push(f);
    }
  }
  return parts
    .filter((p): p is string => typeof p === 'string' && p.length > 0)
    .join('\n')
    .toLowerCase();
}

/**
 * compareItems is the ONE comparator behind both row order and bucket order.
 *
 * Total by construction: every branch ends on the id, so two holds are never
 * "equal" and the order cannot reshuffle between renders. That is not a
 * theoretical worry here — the queue is written in bulk by a scan, so holds
 * sharing a `created_at` to the second are the normal case, not the exotic one,
 * and a comparator that returned 0 for them would leave their order at the mercy
 * of whatever the fetch happened to hand back.
 */
export function compareItems(a: ReviewItem, b: ReviewItem, sortBy: RegroupSort): number {
  if (sortBy === 'kind') {
    const byLabel = labelForKind(a.kind).localeCompare(labelForKind(b.kind));
    if (byLabel !== 0) return byLabel;
    // Within a kind, newest first — the server's own order, kept rather than
    // re-derived differently.
    const byDate = b.created_at.localeCompare(a.created_at);
    if (byDate !== 0) return byDate;
    return b.id.localeCompare(a.id);
  }
  if (sortBy === 'newest') {
    const byDate = b.created_at.localeCompare(a.created_at);
    if (byDate !== 0) return byDate;
    return b.id.localeCompare(a.id);
  }
  const byDate = a.created_at.localeCompare(b.created_at);
  if (byDate !== 0) return byDate;
  return a.id.localeCompare(b.id);
}

export function useRegroupLane(toast: Toast, active = true): RegroupLane {
  const [items, setItems] = useState<ReviewItem[]>([]);
  // Holds skipped for now, by id, with their kind so a kind-scoped bulk action
  // can leave out exactly its own. Never reconciled against a refetch: nothing
  // was decided, so the server still lists them.
  const [skippedHolds, setSkippedHolds] = useState<ReadonlyMap<string, string>>(() => new Map());
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [busyItems, setBusyItems] = useState<Set<string>>(new Set());
  const [busyKinds, setBusyKinds] = useState<Set<string>>(new Set());
  const [chosenActions, setChosenActions] = useState<Record<string, string>>({});
  const [skipsByKind, setSkipsByKind] = useState<Record<string, ReviewBulkSkip[]>>({});
  const [failedByKind, setFailedByKind] = useState<Record<string, ReviewBulkFail[]>>({});
  const [unrecordedByKind, setUnrecordedByKind] = useState<Record<string, ReviewBulkFail[]>>({});
  const [notesByKind, setNotesByKind] = useState<Record<string, ReviewBulkNote[]>>({});
  const [reloadToken, setReloadToken] = useState(0);
  const [filters, setFiltersState] = useState<RegroupFilters>(REGROUP_INITIAL_FILTERS);
  // The debounced twin of filters.search. The raw value drives the text field so
  // typing never lags; this one drives the buckets. Shared with useDupesLane --
  // the mechanism is identical in both lanes, so it lives in one place.
  const debouncedSearch = useDebouncedSearch(filters.search, REGROUP_SEARCH_DEBOUNCE_MS);
  // The search term the rows currently in `items` were fetched under. '' means
  // "these rows are the unsearched queue".
  const [appliedSearch, setAppliedSearch] = useState('');
  // Ref mirror, so the load effect can read the previously-applied term without
  // taking it as a dependency (which would re-fire the effect on every apply).
  const appliedSearchRef = useRef('');

  // The badge count is shared, genuinely global, and already polled by App.tsx.
  // The lane READS it for honest per-kind totals rather than counting its own
  // loaded rows and calling that the total.
  const byKind = useReviewStore((s) => s.byKind);
  const storeCount = useReviewStore((s) => s.count);
  const applyingTotal = useReviewStore((s) => s.applying);
  const needsAttentionTotal = useReviewStore((s) => s.needsAttention);
  const loadCount = useReviewStore((s) => s.loadCount);

  const abortRef = useRef<AbortController | null>(null);
  // Which kind the rows on screen were fetched for. Changing the kind must not
  // leave the previous kind's rows sitting there looking like an answer while
  // the new request is in flight — that is the "a failed, an empty and a hung
  // request all render identically" failure in its stale-data form. Search is
  // NOT in this key; the effect below says why.
  const fetchedKindRef = useRef<string | null>(null);
  /**
   * Monotonic ordering for the two writers of `items`.
   *
   * 🔴 A KIND COMPARISON CANNOT EXPRESS THIS. The first version of this guard
   * asked "is this response for the kind on screen?", which closes the
   * cross-kind case and nothing else. Row busy state is PER ITEM, so every
   * other row stays clickable while one is applying: a reviewer triaging
   * quickly approves a1 then a2, both reloads are in flight for the SAME kind,
   * and if a1's response (read from the server before a2's write) lands last it
   * overwrites a2's — the hold the reviewer just decided reappears in the list
   * with no error and no spinner, and approving it again either 409s or
   * re-applies a destructive `combine`.
   *
   * `reqSeq` is bumped by BOTH the load effect and reload(); `appliedSeq` is the
   * newest response already painted. A response older than what is on screen is
   * dropped. That covers ordering BETWEEN responses: two reloads of one kind, or
   * a reload that lands after a load issued later. It does NOT cover a response
   * for a kind the lane has since left, when nothing newer has been painted yet:
   * a reload issued before a kind switch carries a sequence number newer than
   * anything applied, so the guard lets it through while the switch's own
   * request is still out. That half is reload()'s kind check against
   * `latestRef`, and the two guards are both needed. The first version of the
   * kind check was removed once as "subsumed by the sequence guard"; it is not.
   * This also removes the `null`-sentinel question entirely: a first reload
   * carries seq 1 against appliedSeq 0 and applies.
   */
  const reqSeq = useRef(0);
  const appliedSeq = useRef(0);

  const setFilters = useCallback((patch: Partial<RegroupFilters>) => {
    setFiltersState((prev) => ({ ...prev, ...patch }));
  }, []);

  const clearFilters = useCallback(() => {
    setFiltersState((prev) => ({ ...prev, kind: '', search: '' }));
    // No manual clear of the debounced twin: useDebouncedSearch collapses an
    // empty value in the same tick precisely so "Clear filters" cannot appear
    // to do nothing for a quarter of a second.
  }, []);

  const kindFilter = filters.kind;
  // The DEBOUNCED term, never filters.search: this feeds a network request, so
  // it must change once per pause in typing and not once per keystroke.
  const searchFilter = debouncedSearch.trim();

  /**
   * The ONE request this lane makes for rows, and the ONE way a response is
   * applied.
   *
   * Both call sites -- the mount/refresh effect below and reload() after an
   * approve, reject or bulk action -- used to build these params separately,
   * and reload's copy carried a comment asserting it sent "the SAME filter as
   * the mount fetch". Nothing enforced that. A comment is not a control: a
   * param added to one and not the other silently changes which holds come back
   * after a reviewer decides one, and the lane would look fine while showing
   * the wrong set.
   *
   * The differences that ARE deliberate stay at the call sites, where they can
   * be read next to the reason for them: the effect passes an abort signal and
   * surfaces errors, reload passes none and swallows them because the ACTION
   * succeeded and stale rows are not a failed action.
   */
  const fetchPage = useCallback(
    (signal?: AbortSignal) =>
      api.getReviewItems(
        {
          status: 'pending',
          limit: REGROUP_FETCH_LIMIT,
          // Pushed down so the fetch budget is spent on the kind being worked.
          // Omitted entirely when empty: getReviewItems only sets the param for
          // a truthy kind, and sending `kind=` would be a filter for the empty
          // kind rather than for no filter.
          ...(kindFilter ? { kind: kindFilter } : {}),
          // Pushed down for a stronger reason than kind: without it the search
          // box searches the 500 rows that LOADED, not the queue. Measured on
          // production 2026-09-01, regroup.ambiguous alone held 714 pending
          // holds, so 214 of them could not be found by typing -- and setting
          // the kind dropdown did not help, because they were all one kind.
          ...(searchFilter ? { search: searchFilter } : {}),
        },
        { ...(signal ? { signal } : {}), timeoutMs: REGROUP_FETCH_TIMEOUT_MS }
      ),
    [kindFilter, searchFilter]
  );

  // The request this lane would make RIGHT NOW: the latest fetchPage and the kind
  // and term it is built for. reload() reads it at call time and again when its
  // response lands, because reload is held by callers that outlive a kind switch.
  // runItemAction and bulkAction await an approve or reject and only then call
  // the reload they captured when they started; a switch made while that call
  // was in flight would otherwise send the refresh for the OLD kind, with a
  // sequence number newer than the switch's own, and paint that kind's rows for
  // good. Written in a layout effect, not a passive one, so no response can land
  // between a commit that changed the kind and the ref learning of it. Not
  // gated on `active` and not tied to the load effect's `fetchedKindRef`, which
  // is only written while the lane is showing: a reload can land after the lane
  // went inactive, and a kind changed while inactive must still drop it.
  const latestRef = useRef({ fetchPage, kind: kindFilter, search: searchFilter });
  useLayoutEffect(() => {
    latestRef.current = { fetchPage, kind: kindFilter, search: searchFilter };
  }, [fetchPage, kindFilter, searchFilter]);

  const applyPage = useCallback((page: ReviewItemsPage, term: string) => {
    setItems(page.items ?? []);
    setTotal(page.total ?? 0);
    // WHICH TERM THESE ROWS ARE AN ANSWER TO. Not cosmetic: the local predicate
    // below must stand down once the server has answered for the term in the
    // box, or it subtracts rows the server matched. See its comment.
    setAppliedSearch(term);
    appliedSearchRef.current = term;
  }, []);

  useEffect(() => {
    if (!active) return;
    abortRef.current?.abort();
    const ctrl = new AbortController();
    abortRef.current = ctrl;

    // KIND ONLY, deliberately -- search is pushed to the server now too, but it
    // must NOT clear the rows, for two reasons that point the same way:
    //
    //   - Narrowing needs no clear. The client-side predicate below still runs,
    //     and it hides every non-matching loaded row on the KEYSTROKE, a quarter
    //     of a second before this request is even issued. There is no window in
    //     which a row is shown under a term it does not match.
    //   - Widening must not clear. Clearing the search box, or "Clear filters",
    //     asks for a SUPERSET of what is already on screen. Blanking the list to
    //     re-fetch rows the reviewer is already looking at is a visible flash
    //     that says "gone" about rows that never went anywhere.
    //
    // Kind has neither property: there is no client-side kind predicate, so
    // without this clear the previous kind's holds sit under the new kind's
    // heading looking like an answer until the response lands.
    if (fetchedKindRef.current !== null && fetchedKindRef.current !== kindFilter) {
      setItems([]);
      setTotal(0);
    }
    fetchedKindRef.current = kindFilter;

    setLoading(true);
    setError(null);

    // The term the rows on screen answered BEFORE this request. Read from a ref
    // rather than the state so it does not become an effect dependency and
    // re-fire the effect on every successful apply.
    const previousTerm = appliedSearchRef.current;

    const seq = ++reqSeq.current;
    fetchPage(ctrl.signal)
      .then((page) => {
        if (ctrl.signal.aborted || seq < appliedSeq.current) return;
        appliedSeq.current = seq;
        applyPage(page, searchFilter);
      })
      .catch((err: unknown) => {
        // An abort is this hook cancelling its own request, not a failure the
        // reviewer should see. A TIMEOUT is not an abort in that sense — it
        // means the server never answered, and it must reach the reviewer.
        if (ctrl.signal.aborted) return;
        // 🔴 STALE ROWS UNDER AN ERROR BANNER ARE THREE WRONG NUMBERS.
        //
        // If the request that failed was for a NEW term, the rows still on
        // screen answer the old one, `total` counts the old one's matches, and
        // the queue chip is derived from that. The reviewer would see a banner
        // over a plausible-looking result set with no way to tell which of the
        // numbers the error invalidated. A failed request for the SAME term is
        // a refresh that did not land, and its rows are still a correct answer,
        // so those stay. The "widening must not clear" rule below is about the
        // SUCCESS path and does not extend to this.
        //
        // No kind clause here, deliberately. A failed request for a NEW kind has
        // no old kind's rows to clear: this effect emptied the lane when the
        // kind changed, and reload() drops any page for a kind the lane has left
        // (see its kind check), so nothing but this effect can put rows on
        // screen under a kind it was not fetched for. A clause here would be
        // unreachable, and a branch no test can reach is not defence in depth.
        if (previousTerm !== searchFilter) {
          setItems([]);
          setTotal(0);
          setAppliedSearch(searchFilter);
          appliedSearchRef.current = searchFilter;
        }
        setError(err instanceof Error ? err.message : 'Failed to load the review queue');
      })
      .finally(() => {
        // 🔴 CLEARED HERE, NOT IN EITHER BRANCH ABOVE.
        //
        // This effect set `loading`, so this effect owns clearing it, on every
        // way the request can settle -- including the superseded-drop, which
        // returns early from the `then` above. That path is reachable: reload()
        // carries no abort signal on purpose, so an action's refresh can land
        // AFTER a later load request was issued and win the ordering guard;
        // the load's response is then dropped before it can clear the flag and
        // the progress bar runs forever. A hung request and a superseded one
        // would render identically, which is this file's recurring failure in
        // its third form.
        //
        // Guarded on `aborted` because a newer run of this effect has already
        // set `loading` true for its own request; clearing it here would report
        // that request finished.
        if (!ctrl.signal.aborted) setLoading(false);
      });

    return () => ctrl.abort();
  }, [active, reloadToken, kindFilter, searchFilter, fetchPage, applyPage]);

  // Keep the shared count fresh when the lane opens, so per-kind totals are not
  // stale on first paint while waiting for the next poll tick.
  useEffect(() => {
    if (!active) return;
    void loadCount();
  }, [active, loadCount, reloadToken]);

  const refresh = useCallback(() => setReloadToken((t) => t + 1), []);

  // One PARSED payload per loaded row, keyed by id.
  //
  // `payload` arrives as a JSON string on the wire and three separate places
  // want it back: this lane's search index, its actionFor, and the spine's row
  // renderer. The first was already built once per page; the other two called
  // parsePayload inline, per row, on EVERY render pass -- two JSON.parse calls
  // per row, so ~1,000 of them per pass at REGROUP_FETCH_LIMIT. The comment on
  // searchTextFor already said re-parsing 500 payloads per keystroke "is the
  // difference between a responsive box and a janky one"; the render path was
  // doing exactly that and the index it needed was sitting next to it.
  //
  // Parsing once here also makes the returned object identity stable across
  // renders, which is what lets a memoized row skip re-rendering at all.
  const payloadIndex = useMemo(() => {
    const index = new Map<string, ReviewPayload | null>();
    for (const item of items) index.set(item.id, parsePayload(item.payload));
    return index;
  }, [items]);

  // has(), not `?? parsePayload(...)`. A payload that legitimately fails to
  // parse is stored as null, and a nullish fallback would re-parse precisely
  // those rows on every render -- the unparseable ones, forever.
  const payloadFor = useCallback(
    (item: ReviewItem): ReviewPayload | null =>
      payloadIndex.has(item.id) ? (payloadIndex.get(item.id) ?? null) : parsePayload(item.payload),
    [payloadIndex]
  );

  // One search index per loaded page, keyed by id. Recomputed when the rows
  // change, NOT when the query changes — the query is compared against it.
  const searchIndex = useMemo(() => {
    const index = new Map<string, string>();
    // payloadFor, NOT `payloadIndex.get(item.id) ?? null`. searchTextFor's
    // second parameter distinguishes `undefined` ("I do not have it, parse it")
    // from `null` ("there is none"); `?? null` collapses a miss into a definite
    // null and defeats exactly the fallback the signature exists for, silently
    // dropping that row's folder, title and member paths out of the search
    // index. payloadFor already draws that distinction correctly.
    for (const item of items) index.set(item.id, searchTextFor(item, payloadFor(item)));
    return index;
  }, [items, payloadFor]);

  const query = debouncedSearch.trim().toLowerCase();

  const buckets = useMemo(() => {
    // Loaded-per-kind is counted BEFORE the search, because it is what the
    // truncation warning and the bulk-scope numbers are about.
    const loadedPerKind = new Map<string, number>();
    for (const item of items) {
      loadedPerKind.set(item.kind, (loadedPerKind.get(item.kind) ?? 0) + 1);
    }

    // 🔴 THE LOCAL PASS COVERS THE ROUND TRIP, NOT THE DEBOUNCE, AND IT IS NOT
    // A SECOND OPINION.
    //
    // Note WHAT IT IS KEYED ON: `query` comes from `debouncedSearch`, not from
    // `filters.search`. So it does not narrow on the keystroke -- it narrows at
    // the same instant the request is issued, and covers the window between
    // that and the response landing. An earlier draft of this comment claimed
    // the keystroke; a test asserting it failed, which is the only reason the
    // claim was checked at all.
    //
    // The moment the server has answered for the term in the box, it must stand
    // down -- because it does not match the same things the server does, and the
    // direction that matters is the one where it matches LESS.
    //
    // searchTextFor indexes payload.folder / survivorTitle / derived_title /
    // title / files[]. The server walks EVERY string leaf, which includes
    // recommendationReason -- by its producer's own comment "the sentence a
    // reviewer actually reads" -- plus recommendedAction, proposedAction and
    // confidence. So a reviewer types a word off the sentence on screen, the
    // server finds the hold, and this filter would throw it away: 1 matched,
    // 0 shown, and the row still unfindable. That is the exact defect the
    // server-side search was added to fix, wearing a different hat.
    //
    // Comparing case-folded because the server matches case-insensitively; the
    // question is "has the server answered for THIS term", not "is the string
    // byte-identical".
    const serverAnsweredThisTerm = serverAnsweredTerm(appliedSearch, query);
    const unskipped = skippedHolds.size === 0 ? items : items.filter((item) => !skippedHolds.has(item.id));
    const visible =
      query && !serverAnsweredThisTerm
        ? unskipped.filter((item) => (searchIndex.get(item.id) ?? '').includes(query))
        : unskipped;
    const skippedPerKind = new Map<string, number>();
    for (const kind of skippedHolds.values()) {
      skippedPerKind.set(kind, (skippedPerKind.get(kind) ?? 0) + 1);
    }

    // One sorted pass feeds both orders: a Map keeps insertion order, so the
    // bucket sequence follows the first row of each kind under the same
    // comparator that ordered the rows. Array.prototype.sort is stable per
    // spec, and the comparator is total anyway, so neither is relied on alone.
    const sorted = [...visible].sort((a, b) => compareItems(a, b, filters.sortBy));

    const map = new Map<string, ReviewItem[]>();
    for (const item of sorted) {
      const list = map.get(item.kind) ?? [];
      list.push(item);
      map.set(item.kind, list);
    }

    return Array.from(map.entries()).map(([kind, kindItems]) => {
      const loadedForKind = loadedPerKind.get(kind) ?? kindItems.length;
      // Fall back to the loaded count when the polled map has no entry for
      // this kind. Claiming a total we do not have would be worse than
      // claiming a small one.
      // Skipped holds are not part of "all": the bulk action leaves them out
      // (exclude_ids), so the number on the button must too.
      const totalForKind = Math.max(
        0,
        (byKind[kind] ?? loadedForKind) - (skippedPerKind.get(kind) ?? 0)
      );
      return {
        kind,
        label: labelForKind(kind),
        items: kindItems,
        loadedForKind,
        totalForKind,
        // 🔴 NOT MEASURABLE UNDER A SEARCH, so it is not claimed under one.
        //
        // `loadedForKind` counts the rows that came back, which the server has
        // now narrowed by the search term. `totalForKind` comes from the polled
        // /review/count map, which is NOT search-scoped -- there is no per-kind
        // MATCH count anywhere. Comparing them under a search asks "did we fail
        // to load rows that exist?" and answers with "did the search hide some?",
        // which is true of every useful search: on production shape a three-hit
        // search in regroup.ambiguous would render a warning-coloured "3 of 714".
        //
        // The doc block at the top of this file already forbids exactly this --
        // "the one warning that means something" stops being readable if it
        // fires on every keystroke. It named `visible` as the number not to feed
        // in; pushing the search to the server made `items` itself narrowed, so
        // the same mistake arrives through a different door.
        //
        // Genuine truncation under a search is still reported, at panel grain,
        // where both sides ARE search-scoped: `loaded < total`.
        truncated: query === '' && totalForKind > loadedForKind,
        hiddenBySearch: loadedForKind - kindItems.length,
      };
    });
  }, [items, byKind, query, appliedSearch, searchIndex, filters.sortBy, skippedHolds]);

  const visible = useMemo(() => buckets.reduce((n, b) => n + b.items.length, 0), [buckets]);

  // Every kind the SERVER holds, unioned with the kinds actually loaded. The
  // polled map is the primary source on purpose: a kind pushed off the end of a
  // truncated page would otherwise be missing from the one control that could
  // bring it back.
  const kindOptions = useMemo(() => {
    const kinds = new Set<string>([...Object.keys(byKind), ...items.map((i) => i.kind)]);
    return Array.from(kinds)
      .map((kind) => ({ kind, label: labelForKind(kind), count: byKind[kind] ?? 0 }))
      .sort((a, b) => a.label.localeCompare(b.label));
  }, [byKind, items]);

  const actionFor = useCallback(
    (item: ReviewItem): string => {
      const override = chosenActions[item.id];
      if (override !== undefined) return override;
      return defaultActionFor(payloadFor(item));
    },
    [chosenActions, payloadFor]
  );

  // runItemAction needs the CURRENT action for a row, but only at the moment a
  // reviewer clicks. Depending on actionFor directly would rebuild approveItem
  // and rejectItem every time any row's dropdown changed, and those two are
  // passed to every row -- so a memoized row would be re-rendered by a change
  // to a DIFFERENT row's action. That is the "memo present and inert" shape
  // DupesPanel warns about. A ref keeps the read current and the identity
  // stable.
  const actionForRef = useRef(actionFor);
  useEffect(() => {
    actionForRef.current = actionFor;
  }, [actionFor]);

  const setAction = useCallback((id: string, value: string) => {
    setChosenActions((prev) => ({ ...prev, [id]: value }));
  }, []);

  const isItemBusy = useCallback((id: string) => busyItems.has(id), [busyItems]);
  const isKindBusy = useCallback((kind: string) => busyKinds.has(kind), [busyKinds]);

  const reload = useCallback(async () => {
    await Promise.all([
      (() => {
        // Reload carries no abort signal ON PURPOSE -- it has to finish so the
        // hold the reviewer just decided actually leaves the list -- so nothing
        // cancels it and it can land after a newer request. It orders itself
        // instead, with two guards that each cover what the other cannot: see
        // reqSeq above.
        //
        // The request is built from the lane's CURRENT kind and term (latestRef),
        // not from this callback's closure: a caller can have captured this
        // reload before a kind switch and invoke it after one.
        const { fetchPage: fetchCurrent, kind, search } = latestRef.current;
        const seq = ++reqSeq.current;
        return fetchCurrent().then((page) => {
          if (seq < appliedSeq.current) return;
          // The lane has moved to another kind since this was issued, so these
          // rows would sit under the wrong heading until the switch's own
          // response arrived -- or for good, if that request fails. Dropped, not
          // refetched: the switch has its own request out and it was issued
          // after the action this reload follows. Checked before appliedSeq is
          // advanced so a dropped page cannot make a newer response look stale.
          if (latestRef.current.kind !== kind) return;
          appliedSeq.current = seq;
          applyPage(page, search);
        });
      })().catch(() => {
        // A failed refresh after a SUCCESSFUL action must not report the
        // action as failed. The rows are stale, not wrong.
      }),
      loadCount(),
    ]);
    // Neither `kindFilter`, `searchFilter` nor `fetchPage` appears here: the body
    // reads them through `latestRef`, which is what keeps this callback and the
    // approve/reject/bulk handlers built on it stable across a kind switch.
  }, [loadCount, applyPage]);

  const runItemAction = useCallback(
    async (item: ReviewItem, action: 'approve' | 'reject') => {
      setBusyItems((prev) => new Set(prev).add(item.id));
      try {
        if (action === 'approve') {
          // Always send the resolved action explicitly. The backend would accept
          // an empty body and use the recommendation, but sending what the UI
          // actually displayed removes any chance of the two disagreeing.
          // updated_at is the version of the hold the row rendered: if a re-scan or
          // another reviewer changed it since, the server refuses (409
          // REVIEW_ITEM_CHANGED) instead of deciding a hold nobody here has seen.
          const chosen = actionForRef.current(item);
          const approved = await api.approveReviewItem(item.id, chosen, item.updated_at);
          // A note means the approve succeeded but needs reading: the apply is off
          // so nothing ran, or it ran and reported something (a combine that left a
          // file unattached). Without this the reviewer sees only the row vanish.
          // `separate` always carries the same routine note (nothing to apply, the
          // decision is only recorded); that is not something to read.
          if (approved?.note && chosen !== 'separate') {
            toast(`Approved, with a note: ${approved.note}`, 'warning');
          }
        } else {
          await api.rejectReviewItem(item.id, item.updated_at);
        }
        await reload();
      } catch (err) {
        // The backend's own message is surfaced verbatim, because a refusal
        // carries a reason the reviewer needs to read and a generic "failed to
        // approve" would hide it. Pretending it succeeded would be worse still:
        // the hold would read as decided while nothing had happened.
        //
        // This used to be justified by `duplicate-of` answering 501. That is no
        // longer true -- duplicate-of has had an apply path since 2026-08-19 --
        // but the behaviour is right on its own terms, so it is the REASON that
        // was rewritten here, not the code.
        //
        // REVIEW_APPLIED_UNRECORDED is not a failure: the apply RAN and only its
        // status write did not. Prefixing it "Failed to approve" would invite the
        // reviewer to treat the merge as not having happened.
        //
        // REVIEW_APPLY_PARTIAL is not a plain failure either: the apply wrote part
        // of the library and the item is now held mid-apply, off the pending list.
        // "Failed to approve" would read as nothing having changed.
        const message = err instanceof Error ? err.message : 'unknown error';
        // Read off the ApiError body by shape rather than `instanceof`, which the
        // tests' automocked api module would defeat.
        const code = (err as { data?: { code?: unknown } } | null)?.data?.code;
        toast(
          code === 'REVIEW_APPLIED_UNRECORDED'
            ? `Applied, but the result was not recorded: ${message}`
            : code === 'REVIEW_ITEM_CHANGED'
              ? `This hold changed since it was shown, so nothing was done. It has been reloaded: check it and decide again.`
              : code === 'REVIEW_RETRY_LATER'
                ? `Nothing was moved: the combine was refused for now, usually because the library index is still loading. Approve again in a little while. (${message})`
                : code === 'REVIEW_APPLY_PARTIAL'
                  ? `The apply changed part of the library before it failed; the item is held mid-apply. Retry or abandon it from the held list. (${message})`
                  : `Failed to ${action} item: ${message}`,
          'error'
        );
        // All of these mean the row on screen is no longer the hold: an unrecorded
        // or partial apply has left the pending list (it is held mid-apply, which
        // the ApplyingAlert count must pick up), and a changed hold must be
        // re-read before anyone decides it.
        if (
          code === 'REVIEW_APPLIED_UNRECORDED' ||
          code === 'REVIEW_APPLY_PARTIAL' ||
          code === 'REVIEW_ITEM_CHANGED'
        ) {
          await reload();
        }
      } finally {
        setBusyItems((prev) => {
          const next = new Set(prev);
          next.delete(item.id);
          return next;
        });
      }
    },
    // actionFor is deliberately absent: it is read through actionForRef at call
    // time, which keeps approveItem/rejectItem stable for the memoized rows.
    [reload, toast]
  );

  const approveItem = useCallback(
    (item: ReviewItem) => void runItemAction(item, 'approve'),
    [runItemAction]
  );
  const rejectItem = useCallback(
    (item: ReviewItem) => void runItemAction(item, 'reject'),
    [runItemAction]
  );

  const bulkAction = useCallback(
    (kind: string, action: 'approve' | 'reject') => {
      void (async () => {
        setBusyKinds((prev) => new Set(prev).add(kind));
        try {
          const exclude = [...skippedHolds].filter(([, k]) => k === kind).map(([id]) => id);
          const result = await api.bulkReviewAction({
            action,
            kind,
            ...(exclude.length > 0 ? { exclude_ids: exclude } : {}),
          });
          const skipped = result.skipped ?? [];
          const failed = result.failed ?? [];
          const unrecorded = result.applied_unrecorded ?? [];
          const itemNotes = result.notes ?? [];
          // Report the skips in the same breath as the successes. Bulk approve
          // runs each hold's OWN recommendation and refuses the undecidable
          // ones; a message quoting only `processed` would let a reviewer
          // believe a bucket was cleared when a third of it is still sitting
          // there. Failed items (an apply that errored) are named too: they keep
          // their status and stay in the list, and the first cause is quoted.
          // `applied_unrecorded` is the opposite case: the apply RAN and only its
          // status write failed, so the toast says approving again records it (it
          // does not re-run the apply). `apply_disabled` says an approve only
          // recorded the decision.
          const notes = [
            skipped.length ? `${skipped.length} skipped, listed below` : '',
            failed.length ? `${failed.length} failed (still in the list; ${failed[0].reason})` : '',
            unrecorded.length
              ? `${unrecorded.length} applied but not recorded, approve again to record (${unrecorded[0].reason})`
              : '',
            itemNotes.length ? `${itemNotes.length} applied with a note to read, listed below` : '',
            action === 'approve' && result.apply_disabled
              ? 'apply is off, so nothing was applied'
              : '',
          ].filter(Boolean);
          toast(
            `${action === 'approve' ? 'Approved' : 'Rejected'} ${result.processed} item${
              result.processed === 1 ? '' : 's'
            }${notes.length ? ` · ${notes.join(' · ')}` : ''}`,
            failed.length || unrecorded.length ? 'error' : notes.length ? 'warning' : 'success'
          );
          // One report per kind, three buckets, each replaced by the latest run. A
          // kind's entry is dropped only when ALL of them are empty (SkipsAlert
          // shows while any is non-empty), so a failure never vanishes with the toast.
          const keep = <T>(prev: Record<string, T[]>, items: T[]) => {
            const next = { ...prev };
            if (items.length) next[kind] = items;
            else delete next[kind];
            return next;
          };
          setSkipsByKind((prev) => keep(prev, skipped));
          setFailedByKind((prev) => keep(prev, failed));
          setUnrecordedByKind((prev) => keep(prev, unrecorded));
          setNotesByKind((prev) => keep(prev, itemNotes));
          await reload();
        } catch (err) {
          toast(
            `Bulk ${action} failed: ${err instanceof Error ? err.message : 'unknown error'}`,
            'error'
          );
        } finally {
          setBusyKinds((prev) => {
            const next = new Set(prev);
            next.delete(kind);
            return next;
          });
        }
      })();
    },
    [reload, toast, skippedHolds]
  );

  const dismissSkips = useCallback((kind: string) => {
    const drop = <T>(prev: Record<string, T>) => {
      const next = { ...prev };
      delete next[kind];
      return next;
    };
    setSkipsByKind(drop);
    setFailedByKind(drop);
    setUnrecordedByKind(drop);
    setNotesByKind(drop);
  }, []);

  const skipItem = useCallback((item: ReviewItem) => {
    setSkippedHolds((prev) => (prev.has(item.id) ? prev : new Map(prev).set(item.id, item.kind)));
  }, []);
  const unskipAll = useCallback(() => {
    setSkippedHolds((prev) => (prev.size === 0 ? prev : new Map()));
  }, []);

  return {
    loading,
    error,
    buckets,
    total,
    // 🔴 `total` IS ONLY THE QUEUE WHEN NOTHING IS PUSHED DOWN.
    //
    // Under a kind filter the fetched `total` is that kind's count, so the
    // all-kinds number has to come from the polled endpoint — the same
    // instrument `totalForKind` already trusts, so the two cannot disagree.
    //
    // A SEARCH IS NOW THE SAME KIND OF NARROWING, and the condition had to
    // learn about it. The old comment here read "unfiltered, the fetched total
    // IS the queue and is preferred: it is the fresher of the two" — true when
    // search never left the browser, and false the moment `q` was added. Left
    // alone it rendered "1 pending" beside a 728-hold queue, because `total`
    // had become the match count. A justification that stops being true does
    // not announce itself; this is the CLAUDE.md worked example, so the
    // condition names both filters rather than the one that existed first.
    queueTotal: kindFilter || searchFilter ? (storeCount > 0 ? storeCount : null) : total,
    applyingTotal,
    needsAttentionTotal,
    loaded: items.length,
    visible,
    oldestSortIsPartial: filters.sortBy === 'oldest' && items.length < total,
    filters,
    setFilters,
    clearFilters,
    filtersActive: Boolean(kindFilter) || query.length > 0,
    kindOptions,
    actionFor,
    payloadFor,
    setAction,
    isItemBusy,
    isKindBusy,
    approveItem,
    rejectItem,
    bulkAction,
    skipItem,
    unskipAll,
    skippedCount: skippedHolds.size,
    skipsByKind,
    failedByKind,
    unrecordedByKind,
    notesByKind,
    dismissSkips,
    refresh,
  };
}
