// file: web/src/hooks/useLibraryQuery.ts
// guid: d4e5f6a7-b8c9-0123-def0-123456789003

import { useState, useEffect, useCallback, useRef } from 'react';
import { useNavigate } from 'react-router';
import * as api from '../services/api';
import { buildCacheKey, useLibraryCache } from '../stores/useLibraryCache';
import { SortField, SortOrder } from '../types';
import type { Audiobook } from '../types';
import { listSearchText, type ParsedSearch } from '../utils/searchParser';
import { foldTag, tagTermValues } from '../utils/tagQuery';
import type { ImportPath } from '../pages/libraryTypes';
import { pagePaths } from '../lib/pagePaths';

/** One batch of book changes: the shape coreEvents' useBookChanges delivers (BookChangeBatch), folded from books.book.changed.v1 frames. */
export interface BooksChangedEvent {
  kind: 'created' | 'updated' | 'deleted';
  ids: string[];
}

/** First retry delay after a failed load. Doubles per consecutive failure. */
const RETRY_BASE_DELAY_MS = 500;
/**
 * Ceiling on the retry backoff. Chosen well under the ~40s memdb warmup window
 * so the Library repopulates within a few seconds of the backend answering,
 * rather than sitting dark for another full backoff period.
 */
const RETRY_MAX_DELAY_MS = 5000;

/**
 * Largest number of soft-deleted rows the panel will ever render at once.
 *
 * This used to be 10000, fetched unconditionally on mount. Measured cost of
 * rendering that list (library-load-perf.spec.ts, axis C): ~14 DOM nodes per
 * row, so 10,000 rows is ~140,000 extra nodes built during a library load — on
 * top of the books — while the panel is COLLAPSED and the user cannot see any
 * of it. See loadSoftDeleted below for why collapsed did not mean unrendered.
 *
 * 500 is a ceiling on the visible list, not on the count: `softDeletedCount`
 * still reports the true total (the API returns it independently of the page
 * size) and the panel says so when the list is truncated. Restoring or purging
 * past 500 is done with the bulk purge control, which never depended on the
 * rows being rendered.
 */
export const SOFT_DELETED_PAGE_SIZE = 500;

export interface UseLibraryQueryFilters {
  author?: string;
  series?: string;
  genre?: string;
  language?: string;
  libraryState?: string;
  showFailed?: boolean;
  hasFileErrors?: boolean;
  fingerprintStatus?: 'none' | 'complete' | 'partial';
  coveragePercentMin?: number;
  coveragePercentMax?: number;
  isPrimaryVersion?: boolean;
  seriesId?: number;
}

/**
 * Every `tag:` term typed in the search box that narrows the request. A query
 * sent whole is read from its text (tagTermValues: the flat parser's field filters
 * miss a term right after "(" and keep a ")" in the value of one right before it,
 * and know nothing of OR or NOT groups); any other query from the parser's field
 * filters.
 */
function typedTags(parsedSearch: ParsedSearch | null): string[] {
  if (parsedSearch?.serverQuery) return tagTermValues(parsedSearch.serverQuery);
  return (parsedSearch?.fieldFilters ?? [])
    .filter((ff) => ff.field === 'tag' && !ff.negated)
    .map((ff) => foldTag(ff.value));
}

function dedupe(tags: Iterable<string>): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  for (const t of tags) {
    if (t && !seen.has(t)) {
      seen.add(t);
      out.push(t);
    }
  }
  return out;
}

/**
 * The tags[] a Library request narrows by: every selected tag AND every
 * `tag:` term in the search box that narrows the whole query (a conjunct: on the top
 * level or in a group that is only ANDed, not negated and not under an OR),
 * deduplicated (the server ANDs them). tags[] is the exact match (the whole tag,
 * case folded), the one the tag chips mean, so a chip stays exact however the rest of
 * the box is written. Until 2026-10-06 only the FIRST parsed `tag:` term was sent,
 * and none at all once a tag was selected, so a second tag chip (or a second typed
 * `tag:`) silently did not narrow.
 *
 * A query the server reads whole (serverQuery) still carries its `tag:` terms in
 * `search=`, where the server applies them as the same exact filter; sending them
 * again as tags[] ANDs the same tag a second time, which changes nothing. A tag
 * term that does not narrow the whole query (under OR, under NOT or `-`, in an
 * alternation, with a pattern or a boost, glued to the tag or after a space) is never
 * sent as tags[]. It is not lost on the way: any text with such a term has boolean
 * structure, which the search parser always sends whole (searchParser.ts,
 * hasBooleanStructure), so the server
 * refuses it with a message the Library shows under the search box. Only a plain
 * conjunct reaches the flat path below.
 */
export function libraryTagsParam(
  selectedTags: string[] | undefined,
  parsedSearch: ParsedSearch | null
): string[] | undefined {
  const out = dedupe([...(selectedTags ?? []), ...typedTags(parsedSearch)]);
  return out.length > 0 ? out : undefined;
}

/**
 * The full list predicate for the Library: what getBooks sends and what the
 * scoped tag facets are computed over. One builder, so the tag chips can
 * never be counted over a different request than the list shows.
 */
export function buildLibraryListOptions(args: {
  debouncedSearch: string;
  parsedSearch: ParsedSearch | null;
  filters: UseLibraryQueryFilters;
  selectedTags: string[];
  sortBy: SortField;
  sortOrder: SortOrder;
  fieldFilters: Array<{ field: string; value: string; negated: boolean; quoted?: boolean }>;
}): api.BookListOptions {
  const { debouncedSearch, parsedSearch, filters, selectedTags, sortBy, sortOrder, fieldFilters } =
    args;
  const searchText = listSearchText(parsedSearch, debouncedSearch);
  // 'deleted' is a client-side concept (marked_for_deletion flag); send no library_state to server
  const libraryState = filters.libraryState === 'deleted' ? undefined : filters.libraryState;
  return {
    search: searchText || undefined,
    sortBy,
    sortOrder,
    tags: libraryTagsParam(selectedTags, parsedSearch),
    libraryState,
    filters: fieldFilters.length > 0 ? JSON.stringify(fieldFilters) : undefined,
    showFailed: filters.showFailed,
    hasFileErrors: filters.hasFileErrors,
    fingerprintStatus: filters.fingerprintStatus,
    coveragePercentMin: filters.coveragePercentMin,
    coveragePercentMax: filters.coveragePercentMax,
    isPrimaryVersion: filters.isPrimaryVersion,
    seriesId: filters.seriesId,
  };
}

interface UseLibraryQueryParams {
  page: number;
  itemsPerPage: number;
  debouncedSearch: string;
  parsedSearch: ParsedSearch | null;
  filters: UseLibraryQueryFilters;
  selectedTags: string[];
  sortBy: SortField;
  sortOrder: SortOrder;
  activeScanOp: api.Operation | null;
  activeOrganizeOp: api.Operation | null;
  setImportPaths: React.Dispatch<React.SetStateAction<ImportPath[]>>;
  navigate: ReturnType<typeof useNavigate>;
  toast: (
    message: string,
    severity?: 'success' | 'error' | 'warning' | 'info',
    action?: { label: string; onClick: () => void }
  ) => void;
  buildFieldFilters: () => Array<{
    field: string;
    value: string;
    negated: boolean;
    quoted?: boolean;
  }>;
  convertBook: (book: api.Book) => Audiobook;
}

export function useLibraryQuery({
  page,
  itemsPerPage,
  debouncedSearch,
  parsedSearch,
  filters,
  selectedTags,
  sortBy,
  sortOrder,
  activeScanOp,
  activeOrganizeOp,
  setImportPaths,
  navigate,
  toast,
  buildFieldFilters,
  convertBook,
}: UseLibraryQueryParams) {
  const [audiobooks, setAudiobooks] = useState<Audiobook[]>([]);
  const [totalCount, setTotalCount] = useState(0);
  const [loading, setLoading] = useState(false);
  // Non-null while the most recent load failed. Consumers MUST consult this
  // before rendering an "empty library" state: an empty `audiobooks` array
  // means "we have nothing to show", which is not the same as "there is
  // nothing to show". The backend is unreachable for ~40s after every deploy
  // while memdb warms over the whole library, so this is routine, not exotic.
  const [loadError, setLoadError] = useState<Error | null>(null);
  // True while a failed load waits on its backoff timer, so the UI can say
  // "reconnecting" instead of showing a silent spinner forever.
  const [isRetrying, setIsRetrying] = useState(false);
  const retryAttemptRef = useRef(0);
  const retryTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const [totalPages, setTotalPages] = useState(1);
  const [softDeletedBooks, setSoftDeletedBooks] = useState<Audiobook[]>([]);
  const [softDeletedCount, setSoftDeletedCount] = useState(0);
  // Purgeable-versus-blocked split of the trash as the last purge pass or
  // preview measured it; null until one has run since the server started.
  const [softDeletedBreakdown, setSoftDeletedBreakdown] = useState<api.PurgeBreakdown | null>(
    null
  );
  // Files an earlier purge pass decided to remove and did not finish (the
  // server's journal). null = unknown (the read failed, or has not happened).
  const [pendingFileRemovals, setPendingFileRemovals] = useState<number | null>(null);
  // Of those, the ones whose folder is missing or empty: a purge cannot decide
  // them, so they are counted apart. null = unknown.
  const [waitingFileRecords, setWaitingFileRecords] = useState<number | null>(null);
  const [softDeletedLoading, setSoftDeletedLoading] = useState(false);

  // Tracks the most recently issued loadAudiobooks call. A response is only
  // applied if it's still the latest one in flight — otherwise a slower,
  // superseded request (e.g. a stale page/offset from just before a
  // page-size or filter change) can resolve after the corrected request and
  // overwrite good data with stale data.
  const latestRequestIdRef = useRef(0);

  // AbortController for the in-flight loadAudiobooks fetch, so a slow tag
  // filter (or any slow query) can be cancelled from the UI. Same pattern as
  // UnifiedDedupTab.tsx / CandidateCompareDrawer.tsx.
  const abortControllerRef = useRef<AbortController | null>(null);

  // The cache key of the rows currently on screen. A load for the SAME key is a
  // refresh of what the user is looking at (after an action, a retry, a manual
  // refresh): it keeps the rows mounted and swaps them when the response lands.
  // Only a load for a DIFFERENT key (page, filter, sort, search changed) shows
  // the spinner. Before 2026-09-27 every reload rendered the spinner in place of
  // the list, the page collapsed to the spinner's height, and the scroll
  // position was lost — "return me to where I was on the page".
  const displayedKeyRef = useRef<string | null>(null);
  const audiobooksRef = useRef<Audiobook[]>([]);
  useEffect(() => {
    audiobooksRef.current = audiobooks;
  }, [audiobooks]);
  // Books created since the list was loaded. Shown as a chip rather than
  // inserted, so rows never move under the user.
  const [newBooksCount, setNewBooksCount] = useState(0);

  /**
   * Load the soft-deleted panel's data.
   *
   * `includeItems` is the whole point of this signature. The panel is collapsed
   * on mount and stays collapsed until the user clicks it, so on the load path
   * only the COUNT is needed — that is what the header chip shows. Asking for
   * `limit=1` still returns the true total in `count`, so the chip is exactly
   * as correct as it was before while the response carries one row instead of
   * ten thousand.
   *
   * This matters because MUI's <Collapse> does not unmount its children when
   * closed. Every row handed to the panel was built, styled and inserted into
   * the DOM on every single library load even though it was invisible;
   * expanding the section afterwards changed the document's node count by
   * exactly zero, which is how that was confirmed rather than assumed.
   * LibrarySoftDeletedSection now also passes `unmountOnExit`, so both halves
   * of that — the fetch and the render — are gone from the load path.
   */
  const loadSoftDeleted = useCallback(async (includeItems = false) => {
    setSoftDeletedLoading(true);
    try {
      const { items, count, purgeBreakdown, pendingFileRemovals, waitingFileRecords } =
        await api.getSoftDeletedBooks(includeItems ? SOFT_DELETED_PAGE_SIZE : 1, 0);
      setSoftDeletedBreakdown(purgeBreakdown);
      setPendingFileRemovals(pendingFileRemovals ?? null);
      setWaitingFileRecords(waitingFileRecords ?? null);
      // Never store rows we did not ask to display. A count-only refresh that
      // left the previous page of rows in state would be fine today, but it
      // would silently re-arm the same "invisible rows in the DOM" trap the
      // moment someone drops the unmountOnExit.
      setSoftDeletedBooks(includeItems ? items : []);
      setSoftDeletedCount(count);
    } catch (e) {
      console.error('Failed to load soft-deleted books', e);
      setSoftDeletedBooks([]);
      setSoftDeletedCount(0);
      setPendingFileRemovals(null);
      setWaitingFileRecords(null);
    } finally {
      setSoftDeletedLoading(false);
    }
  }, []);

  // Held so scheduleRetry can invoke the latest loadAudiobooks without the two
  // useCallbacks depending on each other (which cannot be expressed directly).
  const loadAudiobooksRef = useRef<(() => Promise<void>) | null>(null);

  const cancelPendingRetry = useCallback(() => {
    if (retryTimerRef.current !== null) {
      clearTimeout(retryTimerRef.current);
      retryTimerRef.current = null;
    }
  }, []);

  /** Clears failure state after a load resolves successfully. */
  const clearLoadFailure = useCallback(() => {
    cancelPendingRetry();
    retryAttemptRef.current = 0;
    setIsRetrying(false);
    setLoadError(null);
  }, [cancelPendingRetry]);

  /**
   * Re-attempts a failed load after an exponential backoff, capped at
   * RETRY_MAX_DELAY_MS. Retries indefinitely by design: the failure modes this
   * exists for (memdb warmup after a deploy, a restart, a brief network drop)
   * all resolve on their own, and giving up would strand the user on a screen
   * that never recovers without a manual refresh. The cap keeps recovery
   * prompt once the backend returns.
   */
  const scheduleRetry = useCallback(() => {
    cancelPendingRetry();
    const delay = Math.min(RETRY_MAX_DELAY_MS, RETRY_BASE_DELAY_MS * 2 ** retryAttemptRef.current);
    retryAttemptRef.current += 1;
    setIsRetrying(true);
    retryTimerRef.current = setTimeout(() => {
      retryTimerRef.current = null;
      void loadAudiobooksRef.current?.();
    }, delay);
  }, [cancelPendingRetry]);

  const loadAudiobooks = useCallback(async () => {
    const requestId = ++latestRequestIdRef.current;
    abortControllerRef.current?.abort();
    const controller = new AbortController();
    abortControllerRef.current = controller;
    try {
      const offset = (page - 1) * itemsPerPage;
      const fieldFilters = buildFieldFilters();
      const listOptions = buildLibraryListOptions({
        debouncedSearch,
        parsedSearch,
        filters,
        selectedTags,
        sortBy,
        sortOrder,
        fieldFilters,
      });
      const searchText = listOptions.search ?? '';
      const tagsParam = listOptions.tags;

      // Check cache before fetching.
      //
      // Use filters.libraryState, NOT listOptions.libraryState. That one is
      // deliberately undefined for 'deleted' so no library_state reaches the
      // server — but feeding the same undefined into the cache key made
      // "deleted" and "no state filter" produce an IDENTICAL key. The
      // marked_for_deletion filter is applied after the fetch (below), which
      // the cache-hit return never reaches, so selecting Deleted on a warm
      // cache showed the entire unfiltered library while the Filters chip
      // said 1. It only appeared to work from a cold cache.
      const filterStr = JSON.stringify({
        fieldFilters,
        tagsParam,
        libraryState: filters.libraryState,
        showFailed: filters.showFailed,
        hasFileErrors: filters.hasFileErrors,
        fingerprintStatus: filters.fingerprintStatus,
        coveragePercentMin: filters.coveragePercentMin,
        coveragePercentMax: filters.coveragePercentMax,
        isPrimaryVersion: filters.isPrimaryVersion,
        seriesId: filters.seriesId,
      });
      const cacheKey = buildCacheKey(page, itemsPerPage, searchText, filterStr, sortBy, sortOrder);
      const isRefresh = displayedKeyRef.current === cacheKey && audiobooksRef.current.length > 0;
      if (!isRefresh) setLoading(true);
      const cached = useLibraryCache.getState().getCached(cacheKey);
      if (cached) {
        setAudiobooks(cached.audiobooks);
        setTotalCount(cached.totalCount);
        setTotalPages(cached.totalPages);
        setImportPaths(cached.importPaths);
        displayedKeyRef.current = cacheKey;
        setLoading(false);
        // A cache hit is a resolved load, so any prior failure is over.
        clearLoadFailure();
        return;
      }

      // ONE call, whether or not there is search text.
      //
      // This used to branch: with search it called api.searchBooksPage, which
      // sends only search/limit/offset/show_quarantined. Every other option
      // below — library_state, tags, field filters, AND the sort order — was
      // dropped the moment you typed. Filter to Organized, search an author,
      // and you got matches from every state with the Filters chip still
      // showing its count.
      //
      // The server was never the problem: GetAudiobooks applies the same
      // post-filters on the search path (service_query.go:226). It simply was
      // not being told about them. getBooks hits the same endpoint, so passing
      // `search` here is enough.
      const [page_, folders] = await Promise.all([
        api.getBooks(itemsPerPage, offset, { ...listOptions, signal: controller.signal }),
        api.getImportPaths(controller.signal),
      ]);

      // A newer loadAudiobooks call has since been issued (e.g. page size or
      // filters changed again while this request was in flight) — its
      // response, not this stale one, should win. Drop this result.
      if (requestId !== latestRequestIdRef.current) {
        return;
      }

      const items = page_.items;
      const serverCount = page_.count;

      let convertedBooks: Audiobook[] = items.map(convertBook);

      // Client-side filter for deleted state (marked_for_deletion flag, no server equivalent)
      if (filters.libraryState === 'deleted') {
        convertedBooks = convertedBooks.filter((book) => book.marked_for_deletion);
      }

      const total = serverCount ?? convertedBooks.length;
      const totalPages = Math.max(1, Math.ceil(total / itemsPerPage));
      const importPathsData = folders.map((folder) => ({
        id: folder.id,
        path: folder.path,
        status: 'idle' as const,
        book_count: folder.book_count,
      }));

      // Cache the results
      useLibraryCache.getState().setCached(cacheKey, {
        audiobooks: convertedBooks,
        totalCount: total,
        totalPages,
        importPaths: importPathsData,
      });

      setAudiobooks(convertedBooks);
      setTotalCount(total);
      setTotalPages(totalPages);
      setImportPaths(importPathsData);
      if (displayedKeyRef.current !== cacheKey) setNewBooksCount(0);
      displayedKeyRef.current = cacheKey;
      // Success: this result is authoritative, so an empty list here really
      // does mean an empty library and the empty state may render.
      clearLoadFailure();
    } catch (error) {
      // A cancelled fetch (user clicked Cancel, or a newer request superseded
      // this one and aborted it) is not a failure — skip the error toast/
      // empty-state handling entirely. loading/audiobooks state is already
      // whatever cancelLoad() or the newer request set it to.
      if (error instanceof Error && error.name === 'AbortError') {
        return;
      }
      if (error instanceof api.ApiError && error.status === 401) {
        navigate(pagePaths.login);
        return;
      }
      if (requestId !== latestRequestIdRef.current) {
        return;
      }
      if (error instanceof api.ApiError && error.status >= 500) {
        toast('Server error occurred.', 'error');
      }
      // A 400 is a rejected QUERY — an invalid /regex/, a malformed
      // comparison, an empty value, an unknown field — and its message names
      // the token. It is deliberately NOT toasted: with regex in the grammar,
      // every debounced pause while typing `/^\s*` produces one, and a toast
      // per keystroke pause is noise. loadError carries the message to the
      // search bar's helper text and to an error panel in place of the book
      // list (see queryErrorMessage), where it stays until the query is fixed
      // — never a silent dead page (G118).
      const message = error instanceof Error ? error.message : 'Failed to load audiobooks.';
      if (message.toLowerCase().includes('timeout')) {
        toast('Request timed out.', 'error');
      }
      console.error('Failed to load audiobooks:', error);
      // Deliberately do NOT clear `audiobooks` here. Emptying the list on
      // failure is what made a transient backend outage render as "No
      // Audiobooks Found" — the most alarming possible way to display a
      // temporary error to someone with a 44,000-book library. Keeping the
      // last known-good page means a mid-session blip leaves the shelf intact,
      // and `loadError` tells the UI to say "reconnecting" over the top.
      setLoadError(error instanceof Error ? error : new Error(String(error)));
      // A 4xx is a real client-side problem and retrying cannot fix it.
      // Anything else — network failure, connection refused, 5xx, or the
      // memdb-warmup window after a deploy — is transient by assumption.
      const isTransient =
        !(error instanceof api.ApiError) || error.status === 0 || error.status >= 500;
      if (isTransient) {
        scheduleRetry();
      }
    } finally {
      if (requestId === latestRequestIdRef.current) {
        setLoading(false);
      }
    }
  }, [
    buildFieldFilters,
    debouncedSearch,
    filters,
    itemsPerPage,
    page,
    parsedSearch,
    selectedTags,
    sortBy,
    sortOrder,
    navigate,
    toast,
    setImportPaths,
    convertBook,
    clearLoadFailure,
    scheduleRetry,
  ]);

  // Keep the retry timer pointed at the current closure, so a retry that fires
  // after filters/page changed re-runs the CURRENT query rather than the stale
  // one that happened to fail.
  useEffect(() => {
    loadAudiobooksRef.current = loadAudiobooks;
  }, [loadAudiobooks]);

  // No reload when a scan/organize finishes and no 10 s polling while a scan
  // runs (both removed 2026-09-27). Every book write now arrives as a
  // books.changed event (applyBooksChanged below), which patches exactly the
  // affected rows; reloading the page on top of that only moved the list
  // under the user. activeScanOp/activeOrganizeOp stay in the signature for
  // the callers that still pass them.
  void activeScanOp;
  void activeOrganizeOp;

  /**
   * Apply one `books.changed` event without reloading the list:
   *  - updated: refetch ONLY the ids that are on screen and patch those rows
   *    in place (same position — a row that no longer matches the filter stays
   *    until the next manual refresh rather than vanishing under the pointer);
   *  - deleted: drop those rows and decrement the count;
   *  - created: count them for the "N new books" chip.
   * Every kind drops the page cache so the next navigation is fresh.
   */
  const applyBooksChanged = useCallback(
    async (evt: BooksChangedEvent) => {
      const ids = Array.isArray(evt.ids) ? evt.ids.filter((id) => typeof id === 'string') : [];
      if (ids.length === 0) return;
      useLibraryCache.getState().clear();
      if (evt.kind === 'created') {
        setNewBooksCount((n) => n + ids.length);
        return;
      }
      const idSet = new Set(ids);
      if (evt.kind === 'deleted') {
        const onScreen = audiobooksRef.current.filter((b) => idSet.has(b.id)).length;
        if (onScreen === 0) return;
        setAudiobooks((prev) => prev.filter((b) => !idSet.has(b.id)));
        setTotalCount((c) => Math.max(0, c - onScreen));
        return;
      }
      const visible = audiobooksRef.current.filter((b) => idSet.has(b.id)).map((b) => b.id);
      if (visible.length === 0) return;
      try {
        const fresh = await api.getBooksByIds(visible);
        const byId = new Map(fresh.map((b) => [b.id, convertBook(b)]));
        setAudiobooks((prev) => prev.map((b) => byId.get(b.id) ?? b));
      } catch (e) {
        console.error('books.changed: failed to refetch changed rows', e);
      }
    },
    [convertBook]
  );

  /** Show the books created since the list loaded (the chip's action). */
  const showNewBooks = useCallback(() => {
    setNewBooksCount(0);
    useLibraryCache.getState().clear();
    void loadAudiobooks();
  }, [loadAudiobooks]);

  // clearLibraryCache drops every cached page. Call before loadAudiobooks()
  // after any mutation that hard/soft-deletes, merges, or combines books —
  // otherwise the next reload can serve a stale cached page (same
  // page/itemsPerPage/search/filter/sort key) that still lists books which
  // no longer exist, until the cache's own TTL expires on its own.
  const clearLibraryCache = useCallback(() => {
    useLibraryCache.getState().clear();
  }, []);

  // cancelLoad aborts the in-flight loadAudiobooks fetch and flips loading
  // off immediately — don't wait for the aborted promise to reject and run
  // through its own finally block, since that adds a round trip's worth of
  // latency to what should feel instant.
  const cancelLoad = useCallback(() => {
    abortControllerRef.current?.abort();
    setLoading(false);
    // An explicit cancel must also stop the retry loop, or the request the
    // user just cancelled would quietly come back a second later.
    cancelPendingRetry();
    retryAttemptRef.current = 0;
    setIsRetrying(false);
  }, [cancelPendingRetry]);

  // Never leave a retry timer running past unmount.
  useEffect(() => cancelPendingRetry, [cancelPendingRetry]);

  return {
    audiobooks,
    setAudiobooks,
    totalCount,
    setTotalCount,
    loading,
    loadError,
    isRetrying,
    totalPages,
    softDeletedBooks,
    softDeletedCount,
    softDeletedBreakdown,
    pendingFileRemovals,
    waitingFileRecords,
    softDeletedLoading,
    loadAudiobooks,
    loadSoftDeleted,
    clearLibraryCache,
    cancelLoad,
    applyBooksChanged,
    newBooksCount,
    showNewBooks,
  };
}
