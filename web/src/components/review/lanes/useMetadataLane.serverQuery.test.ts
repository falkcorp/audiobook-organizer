// file: web/src/components/review/lanes/useMetadataLane.serverQuery.test.ts
// guid: 3b6f1d84-7c20-4a95-9e58-c1d70a2b4e63
//
// The Review > Metadata lane's server-side query (view=page), the only way the
// lane loads its queue since 02-PR19 retired the full-index mode.
//
// The shared-case test runs the fixture the Go review query is held to
// (internal/server/handlers/testdata/review_query_cases.json) through the
// lane. The lane has no rows to filter, so its mock server answers only the
// request that case's `query` describes and returns nothing for any other. A
// lane that built a different request than the fixture says gets an empty page
// and fails, so the test cannot pass by echoing its own mock.

import * as fs from 'node:fs';
import * as path from 'node:path';
import { createElement } from 'react';
import { renderHook, render, screen, act, waitFor } from '@testing-library/react';
import { vi, describe, it, expect, beforeEach, afterEach } from 'vitest';
import * as api from '../../../services/api';
import {
  applyCapMessage,
  DEFAULT_BULK_APPLY_MAX_ITEMS,
  EXPORT_QUEUE_CHANGED_MESSAGE,
  FETCH_CHUNK_SIZE,
  MAX_QUERY_APPLYING_IDS,
  MAX_QUERY_SKIPPED_IDS,
  newBatchId,
  PRUNE_BUILDING_MAX_WAIT_MS,
  PRUNE_BUSY_MAX_RETRIES,
  reviewLevelFilters,
  reviewQueryFor,
  useMetadataLane,
  type ChipFilter,
  type MetadataLane,
} from './useMetadataLane';
import { SelectionBar } from '../SelectionBar';

vi.mock('../../../services/api');

const toast = vi.fn();

interface FixtureRow {
  bucket: 'reviewable' | 'unreviewable';
  status: string;
  book: { id: string };
  [k: string]: unknown;
}
interface FixtureCase {
  name: string;
  query: Record<string, string>;
  want_ids: string[];
  want_runtime_hidden: number;
  server_only: boolean;
  want_total: number;
}
const fixture = JSON.parse(
  fs.readFileSync(
    path.resolve(
      __dirname,
      '../../../../../internal/server/handlers/testdata/review_query_cases.json'
    ),
    'utf8'
  )
) as { rows: FixtureRow[]; facets: Record<string, unknown>; cases: FixtureCase[] };

const rowById = new Map(fixture.rows.map((r) => [r.book.id, r as unknown as api.CandidateResult]));
const sharedCases = fixture.cases.filter((c) => !c.server_only);

type IndexResponse = Awaited<ReturnType<typeof api.getCachedReviewResults>>;

function indexPayload(rows: api.CandidateResult[]): IndexResponse {
  return {
    results: rows,
    total_count: rows.length,
    matched: 0,
    no_match: 0,
    errors: 0,
  } as unknown as IndexResponse;
}

/** The request a page params object stands for, as a comparable string. */
function paramString(params: Record<string, unknown>): string {
  return Object.entries(params)
    .filter(([k, v]) => k !== 'limit' && k !== 'offset' && v !== undefined)
    .map(([k, v]) => [k, Array.isArray(v) ? v.join(',') : String(v)] as const)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k}=${v}`)
    .join('&');
}

/**
 * What the server is asked for by a case: its `query`, minus what the server
 * ignores. A chip view pauses every filter but the Title, so only those two
 * keys can change its answer (the lane sends only those two).
 */
function expectedRequest(query: Record<string, string>): string {
  const kept = query.chip
    ? Object.fromEntries(Object.entries(query).filter(([k]) => k === 'chip' || k === 'q'))
    : query;
  return paramString(kept);
}

/** Put the lane in exactly the state a case's query describes, everything else off. */
async function applyCase(lane: { current: MetadataLane }, query: Record<string, string>) {
  const on = (k: string) => query[k] === 'true';
  act(() =>
    lane.current.setFilters({
      sourceFilter: query.source ?? null,
      titleFilter: query.q ?? '',
      confidenceThreshold: Number(query.min_confidence ?? 0),
      hideApplied: on('hide_applied'),
      hideRejected: on('hide_rejected'),
      hideSkipped: on('hide_skipped'),
      hideNoMatch: on('hide_no_match'),
      hideRuntimeDifferences: on('hide_runtime'),
      matchLanguage: on('match_language'),
      onlyWithTranscription: on('has_transcription'),
      onlyTranscriptionMatched: on('transcription_matched'),
      onlyTranscriptionRuntimeFlagged: on('transcription_runtime_flagged'),
      hideMultiBook: on('hide_multi_book'),
    })
  );
  for (const id of (query.skipped ?? '').split(',').filter(Boolean)) {
    act(() => lane.current.dispatch({ lane: 'metadata', type: 'skip', id }));
  }
  for (const id of (query.ungrouped ?? '').split(',').filter(Boolean)) {
    act(() => lane.current.dispatch({ lane: 'metadata', type: 'ungroup', id }));
  }
  if (query.chip) {
    act(() => lane.current.toggleChipFilter(query.chip as ChipFilter));
  }
}

/** A server that answers only the request each case describes. */
function serveFixturePages() {
  const byRequest = new Map(sharedCases.map((c) => [expectedRequest(c.query), c]));
  const requests: string[] = [];
  vi.mocked(api.getReviewPage).mockImplementation(async (params) => {
    const key = paramString(params as Record<string, unknown>);
    requests.push(key);
    const c = byRequest.get(key);
    const rows = c ? c.want_ids.map((id) => rowById.get(id)!) : [];
    return {
      results: rows,
      total_count: rows.length,
      offset: 0,
      limit: 25,
      generation: 'g1',
      facets: {
        ...fixture.facets,
        runtime_hidden: c?.want_runtime_hidden ?? 0,
      },
    } as unknown as api.ReviewPageResponse;
  });
  const unreviewable = fixture.rows
    .filter((r) => r.bucket === 'unreviewable')
    .map((r) => r.book.id);
  vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
    ids: unreviewable,
    total: unreviewable.length,
    generation: 'g1',
  });
  vi.mocked(api.getCachedReviewResults).mockImplementation(async (ids) => {
    const want = new Set(ids);
    return indexPayload(fixture.rows.filter((r) => want.has(r.book.id)) as never);
  });
  return requests;
}

async function runPageCase(c: FixtureCase, requests: string[]) {
  const { result, unmount } = renderHook(() => useMetadataLane(toast));
  await waitFor(() => expect(result.current.loading).toBe(false));
  await applyCase(result, c.query);
  const want = expectedRequest(c.query);
  await waitFor(() => expect(requests.at(-1)).toBe(want));
  await waitFor(() => expect(result.current.loading).toBe(false));
  const out = {
    ids: result.current.filteredResults.map((r) => r.book.id),
    runtimeHidden: result.current.runtimeHiddenCount,
  };
  unmount();
  return out;
}

beforeEach(() => {
  vi.clearAllMocks();
  window.localStorage.clear();
  // Each test sets its own page; the review level default is irrelevant because
  // applyCase writes every filter.
});

describe('the lane against the shared review query cases', () => {
  it('lists the fixture ids and the runtime-hidden count for every shared case', async () => {
    const requests = serveFixturePages();
    let checked = 0;
    for (const c of sharedCases) {
      const page = await runPageCase(c, requests);
      expect(page.ids, `ids: ${c.name}`).toEqual(c.want_ids);
      expect(page.runtimeHidden, `runtime hidden: ${c.name}`).toBe(c.want_runtime_hidden);
      checked += 1;
    }
    expect(checked).toBe(sharedCases.length);
    expect(checked).toBeGreaterThanOrEqual(12);
    process.stdout.write(`shared cases checked against the lane: ${checked}` + '\n');
  }, 120_000);
});

describe('the lane requests', () => {
  function pageOf(ids: string[], total = ids.length, generation = 'g1') {
    return {
      results: ids.map((id) => ({
        book: { id, title: `Title ${id}`, language: 'en' },
        status: 'matched',
        candidate: { source: 'audible', title: 'Work', author: 'Author 01', score: 2 },
        candidate_hash: `h-${id}`,
      })),
      total_count: total,
      offset: 0,
      limit: 25,
      generation,
      facets: { ...fixture.facets, total },
    } as unknown as api.ReviewPageResponse;
  }

  beforeEach(() => {
    vi.mocked(api.getCachedReviewResults).mockImplementation(async (ids) =>
      indexPayload(ids.map((id) => pageOf([id]).results[0]) as api.CandidateResult[])
    );
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  /** Selects `ids` with "Select all N matching", so every one carries a pin. */
  async function selectAllPinned(result: { current: MetadataLane }, ids: string[]) {
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids,
      total: ids.length,
      generation: 'g1',
      pins: Object.fromEntries(
        ids.map((id) => [
          id,
          { content_hash: `h-${id}`, source: 'audible', title: 'Work', author: 'Author 01' },
        ])
      ),
    });
    act(() => result.current.selectAllMatching());
    await waitFor(() => expect(result.current.selectedIds.size).toBe(ids.length));
  }

  it('takes the bulk apply cap from the page and never reads the config', async () => {
    // GET /config needs the settings permission, which a reviewer may not
    // hold; a lane that read the cap there would fall back to the default and
    // let a longer apply through its own check.
    vi.mocked(api.getConfig).mockRejectedValue(
      Object.assign(new Error('forbidden'), { status: 403 })
    );
    vi.mocked(api.batchApplyFromCache).mockResolvedValue({
      op_id: 'op1',
      requested: 1,
      write_back: true,
    });
    vi.mocked(api.getReviewPage).mockResolvedValue({
      ...pageOf(['b1']),
      bulk_apply_max_items: 37,
    });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.error).toBeNull();
    expect(api.getConfig).not.toHaveBeenCalled();
    // Every id is pinned, so the only thing that can refuse the apply is the
    // cap: without the cap check the call below would reach the server.
    const ids = Array.from({ length: 38 }, (_, i) => `x${i}`);
    await selectAllPinned(result, ids);
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(applyCapMessage(37, 38), 'error');
    // The twin: exactly the cap, same pins, is sent.
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ids.slice(0, 37) })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
  });

  it('a page without the cap (an older server) keeps the default cap', async () => {
    vi.mocked(api.batchApplyFromCache).mockResolvedValue({
      op_id: 'op1',
      requested: 1,
      write_back: true,
    });
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['b1']));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    const ids = Array.from({ length: DEFAULT_BULK_APPLY_MAX_ITEMS + 1 }, (_, i) => `x${i}`);
    await selectAllPinned(result, ids);
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      applyCapMessage(DEFAULT_BULK_APPLY_MAX_ITEMS, ids.length),
      'error'
    );
  });

  it('takes the lower of the held cap and the one an id list carries', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue({
      ...pageOf(['b1']),
      bulk_apply_max_items: 100,
    });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    const ids = Array.from({ length: 60 }, (_, i) => `x${i}`);
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids,
      total: ids.length,
      generation: 'g1',
      bulk_apply_max_items: 50,
      pins: Object.fromEntries(
        ids.map((id) => [id, { content_hash: `h-${id}`, source: 'audible', title: 'Work' }])
      ),
    });
    act(() => result.current.selectAllMatching());
    await waitFor(() => expect(result.current.selectedIds.size).toBe(60));
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(applyCapMessage(50, 60), 'error');
  });

  it('passes the facets ident_counts through to the rail summary', async () => {
    const identCounts = {
      unasked: 7,
      asked_empty: 4,
      has_candidates: 2,
      applied: 1,
      held: 1,
      missing: 11,
      ready: true,
    };
    const page = pageOf(['b1']);
    vi.mocked(api.getReviewPage).mockResolvedValue({
      ...page,
      facets: { ...page.facets, ident_counts: identCounts },
    });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.summary.ident_counts).toEqual(identCounts);
  });

  it('never loads the review index: no index view, no all=true listing, no unreviewable bucket', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['b1']));
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({ ids: [], total: 0, generation: 'g1' });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    // A chip that needs the unreviewable bucket and a refresh: the two other
    // places the index lane used to call getCachedReviewResults.
    act(() => result.current.toggleChipFilter('no_candidates'));
    await waitFor(() => expect(api.getReviewMatchingIds).toHaveBeenCalled());
    act(() => result.current.refresh());
    await waitFor(() => expect(result.current.loading).toBe(false));
    await waitFor(() => expect(result.current.detailPending.size).toBe(0));
    const calls = vi.mocked(api.getCachedReviewResults).mock.calls;
    // The only remaining caller is the per-page detail fetch: ids, never a
    // listing, never a view, never the unreviewable bucket.
    expect(calls.length).toBeGreaterThan(0);
    // Its only argument is the list of ids (the signature has no listing,
    // view or bucket to send).
    for (const c of calls) {
      expect(c).toHaveLength(1);
      expect(Array.isArray(c[0])).toBe(true);
    }
  });

  it('a burst of 10 keystrokes inside the debounce window sends exactly 1 request', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['b1']));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(api.getReviewPage).toHaveBeenCalledTimes(1);

    for (let i = 1; i <= 10; i++) {
      act(() => result.current.setFilters({ titleFilter: 'chapter'.slice(0, i) }));
      await act(async () => {
        await vi.advanceTimersByTimeAsync(10);
      });
    }
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300);
    });
    await waitFor(() => expect(result.current.loading).toBe(false));

    // 1 at mount, then exactly 1 for the burst.
    expect(api.getReviewPage).toHaveBeenCalledTimes(2);
    expect(vi.mocked(api.getReviewPage).mock.calls[1][0].q).toBe('chapter'.slice(0, 7));
  });

  it('an aborted request never updates state', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const pending: Array<{
      signal?: AbortSignal;
      resolve: (v: api.ReviewPageResponse) => void;
    }> = [];
    vi.mocked(api.getReviewPage).mockImplementation(
      (_params, signal) =>
        new Promise<api.ReviewPageResponse>((resolve) => {
          pending.push({ signal, resolve });
        })
    );
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(pending).toHaveLength(1));
    await act(async () => pending[0].resolve(pageOf(['base'])));
    await waitFor(() => expect(result.current.loading).toBe(false));

    act(() => result.current.setFilters({ titleFilter: 'one' }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(200);
    });
    expect(pending).toHaveLength(2);
    act(() => result.current.setFilters({ titleFilter: 'two' }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(200);
    });
    expect(pending).toHaveLength(3);
    // The superseded request was aborted; the mock ignores that and answers anyway.
    expect(pending[1].signal?.aborted).toBe(true);

    await act(async () => pending[1].resolve(pageOf(['stale'])));
    expect(result.current.pageResults.map((r) => r.book.id)).toEqual(['base']);
    await act(async () => pending[2].resolve(pageOf(['fresh'])));
    expect(result.current.pageResults.map((r) => r.book.id)).toEqual(['fresh']);
    // And an answer for the aborted one arriving last changes nothing.
    await act(async () => pending[1].resolve(pageOf(['stale-again'])));
    expect(result.current.pageResults.map((r) => r.book.id)).toEqual(['fresh']);
  });

  it('select all over 2 pages selects total ids and holds no row objects', async () => {
    const TOTAL = 40_000;
    const ids = Array.from({ length: TOTAL }, (_, i) => `id-${String(i).padStart(6, '0')}`);
    vi.mocked(api.getReviewPage).mockImplementation(async (params) =>
      pageOf(ids.slice(params.offset ?? 0, (params.offset ?? 0) + (params.limit ?? 25)), TOTAL)
    );
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({ ids, total: TOTAL, generation: 'g1' });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setPage(2));
    await waitFor(() => expect(result.current.page).toBe(2));
    await waitFor(() => expect(result.current.loading).toBe(false));

    render(
      createElement(SelectionBar, {
        pageIds: result.current.pageResults.map((r) => r.book.id),
        matchingCount: result.current.filteredCount,
        selectedCount: 0,
        allMatchingSelected: false,
        isSelected: () => false,
        onSelectPage: () => {},
        onSelectAllMatching: () => {},
        onClearSelection: () => {},
      })
    );
    expect(screen.getByText('Select all 40,000 matching')).toBeInTheDocument();

    act(() => result.current.selectAllMatching());
    await waitFor(() => expect(result.current.selectedIds.size).toBe(TOTAL));
    expect(result.current.allMatchingSelected).toBe(true);
    // Ids only: the lane holds the page's rows and nothing for the other 39,975.
    expect(result.current.heldRows.list).toBeLessThanOrEqual(result.current.pageSize);
    expect(result.current.results.length).toBeLessThanOrEqual(result.current.pageSize);
    process.stdout.write(
      `select all: ${result.current.selectedIds.size} ids selected, ` +
        `${result.current.heldRows.list} list rows held, page size ${result.current.pageSize}` +
        '\n'
    );
  });

  // Round 1 (S1) changed what this test asserts: a page of a new generation
  // landing after "select all" refuses the next apply ONCE and lists the
  // matching books again, so the reviewer recovers with one more click
  // instead of being told to select all again forever. It used to assert the
  // selection was emptied and nothing else happened.
  it('a stale generation refuses to apply', async () => {
    armApply();
    const ids = ['a1', 'a2', 'a3'];
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1'], 3, 'g1'));
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids,
      total: 3,
      generation: 'g1',
      pins: pinsOf(ids),
    });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.selectAllMatching());
    await waitFor(() => expect(result.current.selectedIds.size).toBe(3));

    // The queue moves on: the next page response is a new generation.
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1'], 3, 'g2'));
    act(() => result.current.refresh());
    await waitFor(() => expect(api.getReviewPage).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(result.current.loading).toBe(false));

    toast.mockClear();
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids,
      total: 3,
      generation: 'g2',
      pins: pinsOf(ids, (id) => `g2-${id}`),
    });
    act(() => result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids }));
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^The queue changed after you selected all/),
      'warning'
    );
    // Listed again for the current queue, with the current pins...
    await waitFor(() => expect(api.getReviewMatchingIds).toHaveBeenCalledTimes(2));
    // The ids request is issued synchronously by the refused click, but its
    // answer lands later; until it does the lane answers "still being listed
    // again" to the next click. The selection size cannot tell the two apart
    // (narrowing 3 to 3 changes nothing), so wait for the one thing the lane
    // does when the list lands: it reports what left and joined the queue.
    await waitFor(() =>
      expect(toast).toHaveBeenCalledWith(
        expect.stringMatching(/^The matching books were listed again/),
        'info'
      )
    );
    await waitFor(() => expect(result.current.selectedIds.size).toBe(3));
    // ...and the next click goes through with them.
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    expect(sentPins().a1).toMatchObject({ content_hash: 'h-a1' });
    expect(sentPins().a2).toMatchObject({ content_hash: 'g2-a2' });
    expect(sentPins().a3).toMatchObject({ content_hash: 'g2-a3' });
  });

  it('an apply refills the page at once: queued books go out as applying until the op ends', async () => {
    armApply();
    // The op is still running until the test settles it.
    let finish: (v: unknown) => void = () => {};
    vi.mocked(api.pollOperationV2).mockReturnValue(
      new Promise((resolve) => {
        finish = resolve;
      }) as never
    );
    const ids = ['a1', 'a2'];
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2', 'a3'], 3, 'g1'));
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids,
      total: 2,
      generation: 'g1',
      pins: pinsOf(ids),
    });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(vi.mocked(api.getReviewPage).mock.calls[0][0].applying).toBeUndefined();
    act(() => result.current.selectAllMatching());
    await waitFor(() => expect(result.current.selectedIds.size).toBe(2));
    const before = vi.mocked(api.getReviewPage).mock.calls.length;
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    // The page is asked for again right away, with the queued books left out,
    // while the op is still running.
    await waitFor(() => {
      const calls = vi.mocked(api.getReviewPage).mock.calls;
      expect(calls.length).toBeGreaterThan(before);
      expect(calls.at(-1)![0].applying).toEqual(['a1', 'a2']);
    });
    expect(api.pollOperationV2).toHaveBeenCalled();
    // The op ends: the list is read again without them, so a book the worker
    // refused comes back.
    await act(async () => {
      finish({});
    });
    await waitFor(() =>
      expect(vi.mocked(api.getReviewPage).mock.calls.at(-1)![0].applying).toBeUndefined()
    );
  });

  it('the applying list is capped and leaves room for it in the skipped list', () => {
    const applying = Array.from({ length: MAX_QUERY_APPLYING_IDS + 5 }, (_, i) => `p${i}`);
    const skipped = Array.from({ length: MAX_QUERY_SKIPPED_IDS }, (_, i) => `s${i}`);
    const out = reviewQueryFor({
      filters: {
        ...{
          sourceFilter: null,
          titleFilter: '',
          hideApplied: false,
          hideRejected: false,
          hideNoMatch: false,
          matchLanguage: false,
          onlyTranscriptionRuntimeFlagged: false,
          ...reviewLevelFilters('off'),
        },
        hideApplied: true,
        hideSkipped: true,
      },
      chip: null,
      title: '',
      skipped,
      ungrouped: [],
      applying,
    });
    expect(out.applying).toHaveLength(MAX_QUERY_APPLYING_IDS);
    // The most recently queued are kept.
    expect(out.applying).toContain(`p${MAX_QUERY_APPLYING_IDS + 4}`);
    expect(out.applying).not.toContain('p0');
    expect(out.skipped).toHaveLength(MAX_QUERY_SKIPPED_IDS - MAX_QUERY_APPLYING_IDS);
    // Without a row-state switch the list changes nothing, so it is not sent.
    const off = reviewQueryFor({
      filters: {
        ...{
          sourceFilter: null,
          titleFilter: '',
          hideApplied: false,
          hideRejected: false,
          hideNoMatch: false,
          matchLanguage: false,
          onlyTranscriptionRuntimeFlagged: false,
          ...reviewLevelFilters('off'),
        },
        hideSkipped: false,
      },
      chip: null,
      title: '',
      skipped: [],
      ungrouped: [],
      applying,
    });
    expect(off.applying).toBeUndefined();
  });

  it('a write after the last page fetch is left to the per-book pins, never sent hashless', async () => {
    armApply();
    const ids = ['a1', 'a2', 'a3'];
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1'], 3, 'g1'));
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids,
      total: 3,
      generation: 'g1',
      pins: pinsOf(ids),
    });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.selectAllMatching());
    await waitFor(() => expect(result.current.selectedIds.size).toBe(3));
    // No page has been fetched since the select-all.
    expect(api.getReviewPage).toHaveBeenCalledTimes(1);
    // A background op now replaces a2's candidate. Nothing on the client can
    // see that (no page is fetched), so the apply goes out with the hash a2
    // was listed with -- which the server refuses as stale_candidate once the
    // candidate behind it has changed (internal/server/batch_apply_owner_review_test.go).
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    for (const id of ids) {
      expect(sentPins()[id], id).toMatchObject({ origin: 'review_bulk', content_hash: `h-${id}` });
    }
  });

  describe('Search again with retired books in the set', () => {
    // The server leaves retired books (in the trash, or merged into another
    // book) out of a multi-book search and reports them in `retired_skipped`.
    // The toast must say how many books were searched, not how many were asked
    // for, and an all-retired chunk is an answer, not a failure.
    async function laneWithRows(ids: string[]) {
      vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(ids, ids.length, 'g1'));
      vi.mocked(api.pollOperationV2).mockResolvedValue({} as never);
      const { result } = renderHook(() => useMetadataLane(toast));
      await waitFor(() => expect(result.current.loading).toBe(false));
      toast.mockClear();
      return result;
    }
    const confirm = vi.fn(async () => true);

    it('counts only the books searched and says how many retired ones were left out', async () => {
      const result = await laneWithRows(['a1', 'a2', 'a3']);
      vi.mocked(api.batchFetchCandidates).mockResolvedValue({
        operation_id: 'op-1',
        total_books: 2,
        book_count: 2,
        skipped: 0,
        retired_skipped: 1,
      });
      await act(async () => {
        expect(await result.current.searchAgain(['a1', 'a2', 'a3'], confirm)).toBe('op-1');
      });
      const message = String(toast.mock.calls[0][0]);
      expect(message).toMatch(/Searching again for 2 books /);
      expect(message).not.toMatch(/for 3 books/);
      expect(message).toMatch(/1 retired book left out/);
      expect(toast.mock.calls[0][1]).toBe('info');
    });

    it('an all-retired answer starts nothing and says why', async () => {
      const result = await laneWithRows(['a1', 'a2']);
      vi.mocked(api.batchFetchCandidates).mockResolvedValue({
        operation_id: '',
        message:
          'all 2 selected books are retired (in the trash or merged into another book); nothing to fetch',
        book_count: 0,
        skipped: 0,
        retired_skipped: 2,
      });
      await act(async () => {
        expect(await result.current.searchAgain(['a1', 'a2'], confirm)).toBeNull();
      });
      expect(api.pollOperationV2).not.toHaveBeenCalled();
      expect(toast).toHaveBeenCalledTimes(1);
      expect(String(toast.mock.calls[0][0])).toMatch(/2 retired books/);
      expect(String(toast.mock.calls[0][0])).toMatch(/nothing to search/i);
    });

    it('names BOTH causes when books were left out as retired and as already being searched', async () => {
      const result = await laneWithRows(['a1', 'a2', 'a3', 'a4']);
      // Started: 1 searched, 2 retired and 1 already being fetched left out.
      vi.mocked(api.batchFetchCandidates).mockResolvedValue({
        operation_id: 'op-mixed',
        total_books: 1,
        book_count: 1,
        skipped: 1,
        retired_skipped: 2,
      });
      await act(async () => {
        expect(await result.current.searchAgain(['a1', 'a2', 'a3', 'a4'], confirm)).toBe(
          'op-mixed'
        );
      });
      const message = String(toast.mock.calls[0][0]);
      expect(message).toMatch(/Searching again for 1 book /);
      expect(message).toMatch(/2 retired books/);
      expect(message).toMatch(/1 book already being searched/);
    });

    it('an all-declined set with both causes names both, not just the last chunk message', async () => {
      const result = await laneWithRows(['a1', 'a2', 'a3']);
      vi.mocked(api.batchFetchCandidates).mockResolvedValue({
        operation_id: '',
        message: 'those books are already being fetched',
        book_count: 0,
        skipped: 1,
        retired_skipped: 2,
      });
      await act(async () => {
        expect(await result.current.searchAgain(['a1', 'a2', 'a3'], confirm)).toBeNull();
      });
      expect(toast).toHaveBeenCalledTimes(1);
      const message = String(toast.mock.calls[0][0]);
      expect(message).toMatch(/nothing to search/i);
      expect(message).toMatch(/2 retired books/);
      expect(message).toMatch(/1 book already being searched/);
      expect(message).not.toBe('those books are already being fetched');
    });

    it('a last chunk that is all retired does not hide the searches the earlier chunks started', async () => {
      const ids = Array.from({ length: FETCH_CHUNK_SIZE + 3 }, (_, i) => `b${i}`);
      const result = await laneWithRows(ids.slice(0, 3));
      vi.mocked(api.batchFetchCandidates)
        .mockResolvedValueOnce({
          operation_id: 'op-big',
          total_books: FETCH_CHUNK_SIZE,
          book_count: FETCH_CHUNK_SIZE,
          skipped: 0,
          retired_skipped: 0,
        })
        .mockResolvedValueOnce({
          operation_id: '',
          message: 'all 3 selected books are retired',
          book_count: 0,
          skipped: 0,
          retired_skipped: 3,
        });
      await act(async () => {
        expect(await result.current.searchAgain(ids, confirm)).toBe('op-big');
      });
      const message = String(toast.mock.calls.at(-1)?.[0]);
      expect(message).toContain(`Searching again for ${FETCH_CHUNK_SIZE.toLocaleString()} books`);
      expect(message).toMatch(/3 retired books left out/);
    });
  });

  it('a hand-picked selection is not refused by a new generation', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1'], 1, 'g1'));
    vi.mocked(api.batchApplyFromCache).mockResolvedValue({
      op_id: 'op1',
      requested: 1,
      write_back: true,
    });
    vi.mocked(api.pollOperationV2).mockResolvedValue({} as never);
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1'], 1, 'g2'));
    act(() => result.current.refresh());
    await waitFor(() => expect(api.getReviewPage).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(result.current.loading).toBe(false));
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['a1'] })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
  });

  it('rows held in state never exceed the page size', async () => {
    const TOTAL = 40_000;
    const all = Array.from({ length: TOTAL }, (_, i) => `id-${i}`);
    vi.mocked(api.getReviewPage).mockImplementation(async (params) =>
      pageOf(all.slice(params.offset ?? 0, (params.offset ?? 0) + (params.limit ?? 25)), TOTAL)
    );
    let maxList = 0;
    let maxDetails = 0;
    const { result } = renderHook(() => {
      const lane = useMetadataLane(toast);
      maxList = Math.max(maxList, lane.heldRows.list);
      maxDetails = Math.max(maxDetails, lane.heldRows.details);
      return lane;
    });
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setPageSize(50));
    await waitFor(() => expect(result.current.pageResults).toHaveLength(50));
    for (const p of [2, 3, 4]) {
      act(() => result.current.setPage(p));
      await waitFor(() => expect(result.current.page).toBe(p));
      await waitFor(() => expect(result.current.loading).toBe(false));
      await waitFor(() => expect(result.current.detailPending.size).toBe(0));
    }
    expect(maxList).toBeLessThanOrEqual(50);
    expect(maxDetails).toBeLessThanOrEqual(50);
    process.stdout.write(
      `page mode, 40,000 rows on the server: max list rows held ${maxList}, details ${maxDetails}` +
        '\n'
    );
  });

  it('reports the server refusing a Title pattern under the field and keeps the rows', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValueOnce(pageOf(['b1']));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    vi.mocked(api.getReviewPage).mockRejectedValueOnce(
      Object.assign(new Error('pattern too slow'), { status: 400, data: { field: 'q' } })
    );
    act(() => result.current.setFilters({ titleFilter: 'chapter' }));
    await waitFor(() => expect(result.current.titleFilterError).toBe('pattern too slow'));
    expect(result.current.error).toBeNull();
    expect(result.current.pageResults.map((r) => r.book.id)).toEqual(['b1']);
  });

  it('a 400 about another parameter is a page error even with a Title pattern set', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValueOnce(pageOf(['b1']));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    vi.mocked(api.getReviewPage).mockRejectedValueOnce(
      Object.assign(new Error('limit must be a whole number from 1 to 500'), {
        status: 400,
        data: { error: 'limit must be a whole number from 1 to 500' },
      })
    );
    act(() => result.current.setFilters({ titleFilter: 'chapter' }));
    await waitFor(() =>
      expect(result.current.error).toBe('limit must be a whole number from 1 to 500')
    );
    expect(result.current.titleFilterError).toBeNull();
  });

  // --- review round 1 (PR #3944) ------------------------------------------
  //
  // These began as the reviewer's repros, which asserted the bugs; they are
  // inverted here and were measured red on the PR head before the fixes.

  function armApply() {
    vi.mocked(api.batchApplyFromCache).mockResolvedValue({
      op_id: 'op1',
      requested: 1,
      write_back: true,
    });
    vi.mocked(api.pollOperationV2).mockResolvedValue({} as never);
  }

  /** The pins an ids=all&pins=true response carries: one per id, no origin. */
  function pinsOf(ids: string[], hash = (id: string) => `h-${id}`) {
    return Object.fromEntries(
      ids.map((id) => [
        id,
        { content_hash: hash(id), source: 'audible', title: 'Work', author: 'Author 01' },
      ])
    );
  }

  /** The pins argument of the Nth batchApplyFromCache call. */
  function sentPins(call = 0): Record<string, api.ApplyPin> {
    return vi.mocked(api.batchApplyFromCache).mock.calls[call][2] as Record<string, api.ApplyPin>;
  }

  it('a row hand-picked on page 1 and applied from page 2 is sent with the pin captured at the tick', async () => {
    armApply();
    const all = ['p1', 'p2'];
    vi.mocked(api.getReviewPage).mockImplementation(async (params) =>
      pageOf(all.slice(params.offset ?? 0, (params.offset ?? 0) + (params.limit ?? 25)), 2)
    );
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setPageSize(1));
    await waitFor(() => expect(result.current.pageResults.map((r) => r.book.id)).toEqual(['p1']));
    act(() => result.current.setSelection(['p1'], true));
    act(() => result.current.setPage(2));
    await waitFor(() => expect(result.current.pageResults.map((r) => r.book.id)).toEqual(['p2']));
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['p1'] })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    expect(sentPins().p1).toMatchObject({ origin: 'review_bulk', content_hash: 'h-p1' });
  });

  it('select all applies every book with the pin the server listed it with', async () => {
    armApply();
    const ids = ['a1', 'a2', 'a3'];
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1'], 3, 'g1'));
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids,
      total: 3,
      generation: 'g1',
      pins: pinsOf(ids),
    } as api.ReviewMatchingIds);
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.selectAllMatching());
    await waitFor(() => expect(result.current.selectedIds.size).toBe(3));
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    for (const id of ids) {
      expect(sentPins()[id], id).toMatchObject({ origin: 'review_bulk', content_hash: `h-${id}` });
    }
  });

  it('a selection holding a book the lane has no pin for is refused and nothing is sent', async () => {
    armApply();
    const ids = ['a1', 'a2', 'a3'];
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1'], 3, 'g1'));
    // Above the bulk cap the server lists the ids without pins.
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids,
      total: 3,
      generation: 'g1',
      pins_omitted: true,
    } as api.ReviewMatchingIds);
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.selectAllMatching());
    await waitFor(() => expect(result.current.selectedIds.size).toBe(3));
    toast.mockClear();
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^2 selected books were never shown/),
      'warning'
    );
    // Replace parks nothing for an unpinned selection either.
    act(() => result.current.setBulkApplyMode('replace'));
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    expect(result.current.pendingReplace).toBeNull();
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
  });

  it('ids listed at a newer generation than the page apply with their own pins', async () => {
    armApply();
    const ids = ['a1', 'a2', 'a3'];
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(ids, 3, 'g1'));
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids,
      total: 3,
      generation: 'g2',
      pins: pinsOf(ids, (id) => `g2-${id}`),
    } as api.ReviewMatchingIds);
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.selectAllMatching());
    await waitFor(() => expect(result.current.selectedIds.size).toBe(3));
    // An off-page id carries the ids response's pin; on-page ids carry what the
    // page shows. Either way every book is pinned and nothing is refused.
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1'], 3, 'g1'));
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    expect(toast).not.toHaveBeenCalledWith('The queue changed; select all again', 'warning');
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    for (const id of ids) {
      expect((sentPins()[id] as api.CandidatePin).content_hash, id).toBeTruthy();
    }
  });

  it('apply and reject inside the selection re-check window are refused', async () => {
    armApply();
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    let answerPrune: (v: api.ReviewSelectionCheck) => void = () => {};
    vi.mocked(api.checkReviewSelection).mockImplementation(
      () =>
        new Promise<api.ReviewSelectionCheck>((resolve) => {
          answerPrune = resolve;
        })
    );
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    act(() => result.current.setFilters({ confidenceThreshold: 999 }));
    toast.mockClear();
    await act(async () =>
      result.current.dispatch({
        lane: 'metadata',
        type: 'applySelected',
        ids: [...result.current.selectedIds],
      })
    );
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    await act(async () => {
      await result.current.rejectSelected();
    });
    expect(api.markNoMatch).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^The selection is being checked against the new filters/),
      'warning'
    );
    // The check answers: neither book matches the new filters, so neither is kept.
    await waitFor(() => expect(api.checkReviewSelection).toHaveBeenCalled());
    await act(async () =>
      answerPrune({ matching: [], not_matching: ['a1', 'a2'], unknown: [], generation: 'g1' })
    );
    await waitFor(() => expect(result.current.selectedIds.size).toBe(0));
  });

  it('a filter change checks only the SELECTED books with the server, never a library-sized id list', async () => {
    armApply();
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2', 'a3'], 3, 'g1'));
    vi.mocked(api.checkReviewSelection).mockImplementation(async (_p, ids) => ({
      matching: ids.filter((id) => id !== 'a2'),
      not_matching: ids.filter((id) => id === 'a2'),
      unknown: [],
      generation: 'g1',
    }));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    await waitFor(() => expect([...result.current.selectedIds]).toEqual(['a1']));
    expect(api.checkReviewSelection).toHaveBeenCalledTimes(1);
    expect(api.checkReviewSelection).toHaveBeenCalledWith(
      expect.objectContaining({ min_confidence: 50 }),
      ['a1', 'a2'],
      expect.anything()
    );
    // The whole-library id list is not fetched to answer it.
    expect(api.getReviewMatchingIds).not.toHaveBeenCalled();
  });

  it('sends a big selection in pieces no larger than the cap and the chunk limit', async () => {
    const ids = Array.from({ length: 2300 }, (_, i) => `s${i}`);
    vi.mocked(api.getReviewPage).mockResolvedValue({
      ...pageOf(['s0'], ids.length, 'g1'),
      bulk_apply_max_items: 5000,
    });
    vi.mocked(api.checkReviewSelection).mockImplementation(async (_p, chunkIds) => ({
      matching: chunkIds,
      not_matching: [],
      unknown: [],
      generation: 'g1',
    }));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(ids, true));
    act(() => result.current.setFilters({ confidenceThreshold: 10 }));
    await waitFor(() => expect(api.checkReviewSelection).toHaveBeenCalledTimes(3));
    const sizes = vi.mocked(api.checkReviewSelection).mock.calls.map((c) => c[1].length);
    expect(sizes).toEqual([1000, 1000, 300]);
    expect(result.current.selectedIds.size).toBe(2300);
  });

  it('a failed check (a 500) outside a chip keeps the selection, says so and holds bulk apply', async () => {
    armApply();
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    vi.mocked(api.checkReviewSelection).mockRejectedValue(
      Object.assign(new Error('failed to query the review set'), { status: 500, data: {} })
    );
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    await waitFor(() =>
      expect(toast).toHaveBeenCalledWith(
        expect.stringMatching(
          /^Could not check the selection against the new filters\..*clear the selection/
        ),
        'warning'
      )
    );
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
    await waitFor(() => expect(result.current.loading).toBe(false));
    toast.mockClear();
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['a1'] })
    );
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^Actions on the selection are held/),
      'warning'
    );
  });

  it('a failed Title check inside a chip warns, keeps the selection and holds bulk apply until it is cleared', async () => {
    armApply();
    vi.mocked(api.getReviewPage).mockImplementation(async (params) =>
      params.q ? pageOf(['a1'], 1, 'g1') : pageOf(['a1', 'a2'], 2, 'g1')
    );
    vi.mocked(api.checkReviewSelection).mockRejectedValue(new Error('too slow'));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.toggleChipFilter('matched'));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    act(() => result.current.setFilters({ titleFilter: '/^Title a1/' }));
    await waitFor(() => expect(api.checkReviewSelection).toHaveBeenCalled());
    await waitFor(() =>
      expect(toast).toHaveBeenCalledWith(
        expect.stringMatching(/^Could not check the selection against the new title filter/),
        'warning'
      )
    );
    // Kept, not silently trusted.
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
    await waitFor(() => expect(result.current.loading).toBe(false));
    toast.mockClear();
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['a1'] })
    );
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^Actions on the selection are held/),
      'warning'
    );
    // Clearing the selection ends the hold: a book picked from here on is
    // picked from the view on screen.
    act(() => result.current.clearSelection());
    act(() => result.current.setSelection(['a1'], true));
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['a1'] })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
  });

  it('a Title change is still pruned when a paused switch is flipped inside its debounce', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    vi.mocked(api.checkReviewSelection).mockImplementation(async (_params, ids) => ({
      matching: ids.filter((id) => id === 'a1'),
      not_matching: ids.filter((id) => id !== 'a1'),
      unknown: [],
      generation: 'g1',
    }));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.toggleChipFilter('matched'));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    // The Title, then a switch the chip view pauses, before the debounce ends:
    // the second change supersedes the first run, and must not lose its Title.
    act(() => result.current.setFilters({ titleFilter: '/^Title a1/' }));
    act(() => result.current.setFilters({ hideApplied: false }));
    await waitFor(() => expect([...result.current.selectedIds]).toEqual(['a1']));
    expect(api.checkReviewSelection).toHaveBeenCalledWith(
      expect.objectContaining({ bucket: 'any', q: '/^Title a1/' }),
      ['a1', 'a2'],
      expect.anything()
    );
  });

  it('leaving a chip checks the selection against the filters it paused', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    // The queue lists only a1; a2 is a queue book the restored filters hide;
    // u1 is in a chip the queue has no row for.
    vi.mocked(api.checkReviewSelection).mockImplementation(async (_params, ids) => ({
      matching: ids.filter((id) => id === 'a1'),
      not_matching: ids.filter((id) => id === 'a2'),
      unknown: ids.filter((id) => id === 'u1'),
      generation: 'g1',
    }));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.toggleChipFilter('matched'));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2', 'u1'], true));
    act(() => result.current.clearChipFilter());
    await waitFor(() => expect([...result.current.selectedIds].sort()).toEqual(['a1', 'u1']));
    // The question is the full filter over the queue, not the Title over both buckets.
    const last = vi.mocked(api.checkReviewSelection).mock.calls.at(-1)!;
    expect(last[0].bucket).toBeUndefined();
    expect(last[0].hide_no_match).toBe(true);
  });

  it('a Title change inside a chip is not lost by leaving the chip within the debounce', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    // A is selected in the queue, B in a chip the queue has no row for. The
    // Title lists A only. The queue question cannot see B (unknown); only the
    // Title over both buckets says B is hidden.
    vi.mocked(api.checkReviewSelection).mockImplementation(async (ask, ids) =>
      ask.bucket === 'any'
        ? {
            matching: ids.filter((id) => id === 'a1'),
            not_matching: ids.filter((id) => id === 'b1'),
            unknown: [],
            generation: 'g1',
          }
        : {
            matching: ids.filter((id) => id === 'a1'),
            not_matching: [],
            unknown: ids.filter((id) => id === 'b1'),
            generation: 'g1',
          }
    );
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.toggleChipFilter('matched'));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'b1'], true));
    act(() => result.current.setFilters({ titleFilter: '/^Title a1/' }));
    // Leave the chip before the Title's own debounce has run.
    act(() => result.current.clearChipFilter());
    await waitFor(() => expect([...result.current.selectedIds]).toEqual(['a1']));
    expect(api.checkReviewSelection).toHaveBeenCalledWith(
      expect.objectContaining({ bucket: 'any', q: '/^Title a1/' }),
      ['a1', 'b1'],
      expect.anything()
    );
  });

  it('a refused Title pattern outside a chip keeps the selection and shows the refusal', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    vi.mocked(api.checkReviewSelection).mockRejectedValue(
      Object.assign(new Error('invalid regular expression'), {
        status: 400,
        data: { field: 'q', error: 'invalid regular expression' },
      })
    );
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    act(() => result.current.setFilters({ titleFilter: '/^Title (a1/' }));
    await waitFor(() => expect(api.checkReviewSelection).toHaveBeenCalled());
    await waitFor(() =>
      expect(toast).toHaveBeenCalledWith(
        expect.stringMatching(/^The Title filter could not be checked against the selection/),
        'warning'
      )
    );
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
    expect(toast).not.toHaveBeenCalledWith(expect.stringMatching(/so it was cleared/), 'warning');
  });

  it('a busy server holds the selection and the check is asked again after Retry-After', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    vi.mocked(api.checkReviewSelection)
      .mockRejectedValueOnce(
        Object.assign(new Error('busy'), { status: 503, retryAfterMs: 1000, data: {} })
      )
      .mockImplementation(async (_p, ids) => ({
        matching: ids,
        not_matching: [],
        unknown: [],
        generation: 'g1',
      }));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    await waitFor(() =>
      expect(toast).toHaveBeenCalledWith(
        expect.stringMatching(/^The server is busy, so the selection could not be checked yet/),
        'warning'
      )
    );
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
    await waitFor(() => expect(api.checkReviewSelection).toHaveBeenCalledTimes(2), {
      timeout: 4000,
    });
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
  });

  it('a busy server is retried at most PRUNE_BUSY_MAX_RETRIES times, then the hold says so', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    vi.mocked(api.checkReviewSelection).mockRejectedValue(
      Object.assign(new Error('busy'), { status: 503, retryAfterMs: 1000, data: {} })
    );
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    vi.useFakeTimers();
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    for (let i = 0; i < 12; i++) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2000);
      });
    }
    expect(api.checkReviewSelection).toHaveBeenCalledTimes(1 + PRUNE_BUSY_MAX_RETRIES);
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(
        /^The server stayed busy, so the selection could not be checked\..*clear the selection/
      ),
      'warning'
    );
    // No further retry is armed.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(120_000);
    });
    expect(api.checkReviewSelection).toHaveBeenCalledTimes(1 + PRUNE_BUSY_MAX_RETRIES);
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
  });

  it('changing the filters during the retry delay cancels the stale retry', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    vi.mocked(api.checkReviewSelection)
      .mockRejectedValueOnce(
        Object.assign(new Error('busy'), { status: 503, retryAfterMs: 1000, data: {} })
      )
      // The check of the new filters answers slowly, so a stale retry that
      // fired meanwhile would abort it and ask again (a third call).
      .mockImplementation(
        (_p, ids) =>
          new Promise<api.ReviewSelectionCheck>((resolve) => {
            setTimeout(
              () => resolve({ matching: ids, not_matching: [], unknown: [], generation: 'g1' }),
              3000
            );
          })
      );
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    vi.useFakeTimers();
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300); // debounce + the 503: the 1s retry is armed
    });
    expect(api.checkReviewSelection).toHaveBeenCalledTimes(1);
    act(() => result.current.setFilters({ confidenceThreshold: 60 }));
    // In steps, each in its own act: React applies a state update (the stale
    // retry's bump) and re-runs the effect only when an act ends.
    for (let i = 0; i < 14; i++) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(500); // past the stale retry's 1s and the slow answer
      });
    }
    expect(api.checkReviewSelection).toHaveBeenCalledTimes(2);
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
  });

  it('a timed-out selection check is asked again after the default delay, like a busy server', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    vi.mocked(api.checkReviewSelection)
      .mockRejectedValueOnce(
        Object.assign(new Error('Request timed out after 15000ms'), { name: 'ApiTimeoutError' })
      )
      .mockImplementation(async (_p, ids) => ({
        matching: ids.filter((id) => id === 'a1'),
        not_matching: ids.filter((id) => id === 'a2'),
        unknown: [],
        generation: 'g1',
      }));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    vi.useFakeTimers();
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    for (let i = 0; i < 16; i++) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(500);
      });
    }
    expect(api.checkReviewSelection).toHaveBeenCalledTimes(2);
    // The retry succeeded: the books the filters hide are dropped and the hold is over.
    expect([...result.current.selectedIds]).toEqual(['a1']);
  });

  const buildingError = (retryAfterMs = 1000) =>
    Object.assign(new Error('the review snapshot is still being built; retry shortly'), {
      status: 503,
      retryAfterMs,
      data: { code: 'REVIEW_SNAPSHOT_BUILDING' },
    });
  const busyError = () =>
    Object.assign(new Error('busy'), { status: 503, retryAfterMs: 1000, data: {} });
  const timeoutError = () =>
    Object.assign(new Error('Request timed out after 15000ms'), { name: 'ApiTimeoutError' });

  /** Steps the fake clock: the retry delay, then the effect's own debounce, in separate acts. */
  async function stepRetries(cycles: number, delayMs = 1000) {
    for (let i = 0; i < cycles; i++) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(delayMs + 50);
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(400);
      });
    }
  }

  it('a snapshot that is still building is retried far past the busy budget, then the prune completes', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    const mock = vi.mocked(api.checkReviewSelection);
    for (let i = 0; i < 15; i++) mock.mockRejectedValueOnce(buildingError());
    mock.mockImplementation(async (_p, ids) => ({
      matching: ids.filter((id) => id === 'a1'),
      not_matching: ids.filter((id) => id === 'a2'),
      unknown: [],
      generation: 'g1',
    }));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    vi.useFakeTimers();
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(400);
    });
    await stepRetries(16);
    expect(mock).toHaveBeenCalledTimes(16);
    expect(PRUNE_BUSY_MAX_RETRIES).toBeLessThan(15);
    expect([...result.current.selectedIds]).toEqual(['a1']);
    expect(toast).not.toHaveBeenCalledWith(
      expect.stringMatching(/still loading after several minutes/),
      'warning'
    );
  });

  it('a snapshot that never finishes building holds after the wall-clock bound', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    vi.mocked(api.checkReviewSelection).mockRejectedValue(buildingError(60_000));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    vi.useFakeTimers();
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(400);
    });
    await stepRetries(8, 60_000);
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/still loading after several minutes.*clear the selection/),
      'warning'
    );
    const calls = vi.mocked(api.checkReviewSelection).mock.calls.length;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(600_000);
    });
    expect(vi.mocked(api.checkReviewSelection).mock.calls.length).toBe(calls);
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
  });

  it('busy answers and timeouts share one retry budget, apart from the building wait', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    const mock = vi.mocked(api.checkReviewSelection);
    mock
      .mockRejectedValueOnce(buildingError())
      .mockRejectedValueOnce(buildingError())
      .mockRejectedValueOnce(busyError())
      .mockRejectedValueOnce(timeoutError())
      .mockRejectedValueOnce(busyError())
      .mockRejectedValueOnce(timeoutError())
      .mockRejectedValueOnce(busyError())
      .mockRejectedValue(timeoutError());
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    vi.useFakeTimers();
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(400);
    });
    await stepRetries(12, 5000);
    // 2 building (free) + 1 first failure + 5 budgeted retries, then the hold.
    expect(mock).toHaveBeenCalledTimes(2 + 1 + PRUNE_BUSY_MAX_RETRIES);
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/kept taking too long, so it could not be checked/),
      'warning'
    );
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
  });

  it('while the selection is pending or held, every selection-scoped command is disabled and refuses', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    vi.mocked(api.checkReviewSelection).mockRejectedValue(
      Object.assign(new Error('failed to query the review set'), { status: 500, data: {} })
    );
    const confirm = vi.fn(async () => true);
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.selectionSettled).toBe(true);
    expect(result.current.selectionHoldReason).toBeNull();
    act(() => result.current.setSelection(['a1', 'a2'], true));
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    // Pending: the new filters have not been asked about yet.
    expect(result.current.selectionSettled).toBe(false);
    expect(result.current.selectionHoldReason).toMatch(/^The selection is being checked/);
    // Held: the check failed.
    await waitFor(() =>
      expect(result.current.selectionHoldReason).toMatch(/^Actions on the selection are held/)
    );
    await waitFor(() => expect(result.current.loading).toBe(false));
    toast.mockClear();

    await act(async () => {
      expect(await result.current.searchAgain(['a1', 'a2'], confirm)).toBeNull();
    });
    expect(api.batchFetchCandidates).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^Actions on the selection are held/),
      'warning'
    );
    act(() => result.current.skipSelected());
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
    await act(async () => {
      expect(await result.current.rejectSelected()).toBe(0);
    });
    expect(api.markNoMatch).not.toHaveBeenCalled();
    toast.mockClear();
    expect(result.current.refuseUnsettledSelection()).toBe(true);
    expect(toast).toHaveBeenCalledTimes(1);

    // Clearing the selection ends the hold: nothing is left to protect.
    act(() => result.current.setSelection(['a1', 'a2'], false));
    await waitFor(() => expect(result.current.selectionSettled).toBe(true));
    expect(result.current.refuseUnsettledSelection()).toBe(false);
  });

  it('a building answer on view A is not remembered after a visit to view B: returning to A retries', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    const mock = vi.mocked(api.checkReviewSelection);
    // View A answers building, and later (6 minutes on) answers building
    // again before it succeeds. View B never asks: it is settled by clearing
    // the selection, which is a settle with no successful check to reset on.
    mock
      .mockRejectedValueOnce(buildingError())
      .mockRejectedValueOnce(buildingError())
      .mockImplementation(async (_p, ids) => ({
        matching: ids,
        not_matching: [],
        unknown: [],
        generation: 'g1',
      }));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    vi.useFakeTimers();
    // View A: building, so the wall-clock wait starts.
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(400);
    });
    expect(mock).toHaveBeenCalledTimes(1);
    // The reviewer clears the selection and moves to view B: settled, no ask.
    act(() => result.current.setSelection(['a1', 'a2'], false));
    act(() => result.current.setFilters({ confidenceThreshold: 60 }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(400);
    });
    expect(result.current.selectionSettled).toBe(true);
    expect(mock).toHaveBeenCalledTimes(1);
    // More than the wall-clock bound passes, then A again with a selection.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(PRUNE_BUILDING_MAX_WAIT_MS + 60_000);
    });
    act(() => result.current.setSelection(['a1', 'a2'], true));
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(400);
    });
    expect(mock).toHaveBeenCalledTimes(2);
    // Building again: it is waited out (a fresh wait), not held on the stale start.
    expect(toast).not.toHaveBeenCalledWith(
      expect.stringMatching(/still loading after several minutes/),
      'warning'
    );
    await stepRetries(2);
    expect(mock.mock.calls.length).toBeGreaterThanOrEqual(3);
    expect(result.current.selectionSettled).toBe(true);
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
  });

  it('a selection check that times out holds the selection and says how to clear the hold', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 2, 'g1'));
    vi.mocked(api.checkReviewSelection).mockRejectedValue(
      Object.assign(new Error('Request timed out after 15000ms'), { name: 'ApiTimeoutError' })
    );
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setSelection(['a1', 'a2'], true));
    act(() => result.current.setFilters({ confidenceThreshold: 50 }));
    await waitFor(() =>
      expect(toast).toHaveBeenCalledWith(
        expect.stringMatching(
          /^Checking the selection took too long\..*clear the selection or change the filters/
        ),
        'warning'
      )
    );
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a2']);
  });

  it('flags a page whose owner rejections could not be read', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue({
      ...pageOf(['a1']),
      owner_rejections_unavailable: true,
    });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.ownerRejectionsUnavailable).toBe(true);
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1']));
    act(() => result.current.refresh());
    await waitFor(() => expect(result.current.ownerRejectionsUnavailable).toBe(false));
  });

  it('every chunk of a split apply carries one batch id, the batch total and its own index', async () => {
    armApply();
    const ids = Array.from({ length: 1200 }, (_, i) => `c${i}`);
    vi.mocked(api.getReviewPage).mockResolvedValue({
      ...pageOf(['c0'], ids.length, 'g1'),
      bulk_apply_max_items: 5000,
    });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    await selectAllPinned(result, ids);
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    const calls = vi.mocked(api.batchApplyFromCache).mock.calls;
    expect(calls).toHaveLength(3);
    const batches = calls.map((c) => c[4]);
    expect(batches[0]).toEqual({ id: expect.any(String), total: 1200, index: 0 });
    expect(batches.map((b) => b?.index)).toEqual([0, 1, 2]);
    expect(new Set(batches.map((b) => b?.id)).size).toBe(1);
    expect(batches.every((b) => b?.total === 1200)).toBe(true);
  });

  it('a batch refusal from the server is shown as the server said it, after the queued-so-far notice', async () => {
    armApply();
    const ids = Array.from({ length: 1200 }, (_, i) => `c${i}`);
    vi.mocked(api.getReviewPage).mockResolvedValue({
      ...pageOf(['c0'], ids.length, 'g1'),
      bulk_apply_max_items: 5000,
    });
    const message =
      'This chunk was refused: chunks of this batch add up to more than 1200. Earlier chunks were queued.';
    vi.mocked(api.batchApplyFromCache)
      .mockResolvedValueOnce({ op_id: 'op1', requested: 500, write_back: true })
      .mockRejectedValueOnce(
        Object.assign(new Error(message), {
          status: 422,
          data: { code: 'BATCH_EXCEEDED', error: message },
        })
      );
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    await selectAllPinned(result, ids);
    toast.mockClear();
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids })
    );
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^Queued 500 of 1,200 book\(s\) before a request failed/),
      'warning'
    );
    expect(toast).toHaveBeenCalledWith(message, 'error');
    expect(toast).not.toHaveBeenCalledWith(
      expect.stringMatching(/^Failed to start applying/),
      'error'
    );
  });

  it('a batch id is random: 128 bits from getRandomValues when randomUUID is missing', () => {
    vi.stubGlobal('crypto', {
      getRandomValues: (a: Uint8Array) => a.fill(0xab),
    });
    try {
      expect(newBatchId()).toBe('ab'.repeat(16));
    } finally {
      vi.unstubAllGlobals();
    }
    expect(newBatchId()).not.toBe(newBatchId());
  });

  it('a single-request apply carries no batch', async () => {
    armApply();
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['c0', 'c1'], 2, 'g1'));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['c0', 'c1'] })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    expect(vi.mocked(api.batchApplyFromCache).mock.calls[0][4]).toBeUndefined();
  });

  it('Apply page right after a filter change is refused until the new page lands', async () => {
    armApply();
    vi.mocked(api.getReviewPage).mockResolvedValueOnce(pageOf(['a1', 'a2'], 2, 'g1'));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    let land: (v: api.ReviewPageResponse) => void = () => {};
    vi.mocked(api.getReviewPage).mockImplementationOnce(
      () =>
        new Promise<api.ReviewPageResponse>((resolve) => {
          land = resolve;
        })
    );
    // Nothing is selected, so there is no selection to re-check; but the rows
    // on screen (what Apply page sends) still answer the old filters.
    act(() => result.current.setFilters({ confidenceThreshold: 999 }));
    toast.mockClear();
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['a1', 'a2'] })
    );
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^The list has not caught up with the new filters/),
      'warning'
    );
    await waitFor(() => expect(api.getReviewPage).toHaveBeenCalledTimes(2));
    await act(async () => land(pageOf(['a2'], 1, 'g1')));
    await waitFor(() => expect(result.current.loading).toBe(false));
    // A skip changes the request (the skipped list) but not the filters, so it
    // does not hold the next bulk apply up.
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a2'], 1, 'g1'));
    act(() => result.current.dispatch({ lane: 'metadata', type: 'skip', id: 'a1' }));
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['a2'] })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    expect(sentPins().a2).toMatchObject({ content_hash: 'h-a2' });
  });

  /** An export-sized page (limit 500) of `total` rows at `generation`. */
  function exportPage(offset: number, total: number, generation: string) {
    const n = Math.max(0, Math.min(500, total - offset));
    const ids = Array.from({ length: n }, (_, i) => `x-${offset + i}`);
    return { ...pageOf(ids, total, generation), offset, limit: 500 } as api.ReviewPageResponse;
  }

  it('an export restarts once when the queue changes under it', async () => {
    const gens = ['g1', 'g2', 'g2', 'g2'];
    const exportOffsets: number[] = [];
    vi.mocked(api.getReviewPage).mockImplementation(async (params) => {
      if (params.limit !== 500) return pageOf(['b1'], 1, 'g1');
      exportOffsets.push(params.offset ?? 0);
      return exportPage(params.offset ?? 0, 600, gens[exportOffsets.length - 1]);
    });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    let rows: api.CandidateResult[] = [];
    await act(async () => {
      rows = await result.current.exportRows();
    });
    // Page 2 came back at g2: the first read was dropped and done again.
    expect(exportOffsets).toEqual([0, 500, 0, 500]);
    expect(rows).toHaveLength(600);
    expect(new Set(rows.map((r) => r.book.id)).size).toBe(600);
    expect(result.current.exporting).toBe(false);
  });

  it('an export that sees the queue change twice fails instead of writing a wrong file', async () => {
    let n = 0;
    vi.mocked(api.getReviewPage).mockImplementation(async (params) => {
      if (params.limit !== 500) return pageOf(['b1'], 1, 'g1');
      n += 1;
      return exportPage(params.offset ?? 0, 600, `g${n}`);
    });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    let failure: unknown;
    await act(async () => {
      await result.current.exportRows().catch((e: unknown) => {
        failure = e;
      });
    });
    expect((failure as Error).message).toBe(EXPORT_QUEUE_CHANGED_MESSAGE);
    expect(n).toBe(4);
    expect(result.current.exporting).toBe(false);
  });

  it('a second export aborts the first, and an unmount aborts the one in flight', async () => {
    const reads: AbortSignal[] = [];
    vi.mocked(api.getReviewPage).mockImplementation((params, signal) => {
      if (params.limit !== 500) return Promise.resolve(pageOf(['b1'], 1, 'g1'));
      reads.push(signal!);
      return new Promise<api.ReviewPageResponse>((_resolve, reject) => {
        signal?.addEventListener('abort', () =>
          reject(new DOMException('The operation was aborted.', 'AbortError'))
        );
      });
    });
    const { result, unmount } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    let first: Promise<unknown> = Promise.resolve();
    act(() => {
      first = result.current.exportRows().catch((e: unknown) => e);
    });
    await waitFor(() => expect(result.current.exporting).toBe(true));
    act(() => {
      void result.current.exportRows().catch(() => {});
    });
    expect(reads).toHaveLength(2);
    expect(reads[0].aborted).toBe(true);
    expect(((await first) as Error).name).toBe('AbortError');
    expect(result.current.exporting).toBe(true);
    unmount();
    expect(reads[1].aborted).toBe(true);
  });

  it('the skipped list sent is the most recently skipped, a re-skip included', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['b1'], 1, 'g1'));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setFilters({ hideSkipped: true }));
    const ids = Array.from(
      { length: MAX_QUERY_SKIPPED_IDS + 1 },
      (_, i) => `s${String(i).padStart(3, '0')}`
    );
    act(() => {
      for (const id of ids) result.current.dispatch({ lane: 'metadata', type: 'skip', id });
    });
    // s000 is unskipped and skipped again: it is now the most recent skip, so
    // s001 is the oldest and the one left out.
    act(() => result.current.dispatch({ lane: 'metadata', type: 'unskip', id: 's000' }));
    act(() => result.current.dispatch({ lane: 'metadata', type: 'skip', id: 's000' }));
    await waitFor(() => {
      const last = vi.mocked(api.getReviewPage).mock.calls.at(-1)![0];
      expect(last.skipped).toHaveLength(MAX_QUERY_SKIPPED_IDS);
      expect(last.skipped).toContain('s000');
      expect(last.skipped).not.toContain('s001');
    });
    expect(toast).toHaveBeenCalledWith(expect.stringContaining('most recently skipped'), 'warning');
    expect(toast).toHaveBeenCalledWith(expect.stringContaining('hidden as rejected'), 'warning');
  });

  it('a single-row Apply of a page row with no candidate hash is refused, not sent unpinned', async () => {
    armApply();
    const page = pageOf(['a1'], 1, 'g1');
    delete (page.results[0] as { candidate_hash?: string }).candidate_hash;
    vi.mocked(api.getReviewPage).mockResolvedValue(page);
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    vi.useFakeTimers({ shouldAdvanceTime: true });
    act(() => result.current.dispatch({ lane: 'metadata', type: 'apply', id: 'a1' }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(600);
    });
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^This book has no candidate the page can pin/),
      'warning'
    );
  });

  it("a group's Reject right after a filter change is refused until the new page lands", async () => {
    vi.mocked(api.getReviewPage).mockResolvedValueOnce(pageOf(['a1', 'a2'], 2, 'g1'));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    vi.mocked(api.getReviewPage).mockImplementationOnce(
      () => new Promise<api.ReviewPageResponse>(() => {})
    );
    act(() => result.current.setFilters({ confidenceThreshold: 999 }));
    toast.mockClear();
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'rejectGroup', ids: ['a1', 'a2'] })
    );
    expect(api.markNoMatch).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^The list has not caught up with the new filters/),
      'warning'
    );
    // Let the debounced request go out, so the one-shot never-answering mock
    // is used here and not by the next test's first page.
    await waitFor(() => expect(api.getReviewPage).toHaveBeenCalledTimes(2));
  });

  // --- review round 2 (PR #3944) ------------------------------------------
  //
  // The first three began as the round-2 reviewer's repros (which asserted
  // the bugs) and are inverted here; all of these were measured red first.

  /** Select all a1..a3 (page shows a1 at g1), untick a2, then land a g2 page. */
  async function selectAllUntickA2ThenNewGeneration() {
    armApply();
    vi.mocked(api.markNoMatch).mockResolvedValue(undefined as never);
    const ids = ['a1', 'a2', 'a3'];
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1'], 3, 'g1'));
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids,
      total: 3,
      generation: 'g1',
      pins: pinsOf(ids),
    });
    const hook = renderHook(() => useMetadataLane(toast));
    const { result } = hook;
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.selectAllMatching());
    await waitFor(() => expect(result.current.selectedIds.size).toBe(3));
    act(() => result.current.setSelection(['a2'], false));
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a3']);
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1'], 3, 'g2'));
    act(() => result.current.refresh());
    await waitFor(() => expect(api.getReviewPage).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(result.current.loading).toBe(false));
    // The queue moved: a4 joined it.
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids: [...ids, 'a4'],
      total: 4,
      generation: 'g2',
      pins: pinsOf([...ids, 'a4']),
    });
    toast.mockClear();
    return hook;
  }

  it('the refuse-and-relist never re-adds a book unticked after select all, nor adds one that joined', async () => {
    const { result } = await selectAllUntickA2ThenNewGeneration();
    act(() =>
      result.current.dispatch({
        lane: 'metadata',
        type: 'applySelected',
        ids: [...result.current.selectedIds],
      })
    );
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    await waitFor(() => expect(api.getReviewMatchingIds).toHaveBeenCalledTimes(2));
    await waitFor(() =>
      expect(toast).toHaveBeenCalledWith(expect.stringMatching(/1 book joined/), 'info')
    );
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a3']);
    await act(async () =>
      result.current.dispatch({
        lane: 'metadata',
        type: 'applySelected',
        ids: [...result.current.selectedIds],
      })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    expect([...vi.mocked(api.batchApplyFromCache).mock.calls[0][0]].sort()).toEqual(['a1', 'a3']);
  });

  it('Reject selected after the relist never marks a book unticked after select all', async () => {
    const { result } = await selectAllUntickA2ThenNewGeneration();
    await act(async () => {
      await result.current.rejectSelected();
    });
    expect(api.markNoMatch).not.toHaveBeenCalled();
    await waitFor(() => expect(api.getReviewMatchingIds).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(toast).toHaveBeenCalledWith(expect.anything(), 'info'));
    await act(async () => {
      await result.current.rejectSelected();
    });
    const marked = vi.mocked(api.markNoMatch).mock.calls.map((c) => c[0]);
    expect(marked.sort()).toEqual(['a1', 'a3']);
  });

  it('Apply page after select all and a new generation applies the page and leaves the select-all list alone', async () => {
    const { result } = await selectAllUntickA2ThenNewGeneration();
    // Apply page sends the page's rows, which carry fresh pins.
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['a1'] })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    expect(vi.mocked(api.batchApplyFromCache).mock.calls[0][0]).toEqual(['a1']);
    expect(api.getReviewMatchingIds).toHaveBeenCalledTimes(1);
    expect(toast).not.toHaveBeenCalledWith(
      expect.stringMatching(/^The queue changed after you selected all/),
      'warning'
    );
  });

  it('a selected book whose candidate changed while on screen is applied with the candidate last shown', async () => {
    armApply();
    let hash = 'h1';
    const rowsFor = (ids: string[], total: number) => {
      const p = pageOf(ids, total, 'g1');
      p.results.forEach((r) => {
        if (r.book.id === 'p1') (r as { candidate_hash: string }).candidate_hash = `${hash}-p1`;
      });
      return p;
    };
    const all = ['p1', 'p2'];
    vi.mocked(api.getReviewPage).mockImplementation(async (params) =>
      rowsFor(all.slice(params.offset ?? 0, (params.offset ?? 0) + (params.limit ?? 25)), 2)
    );
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setPageSize(1));
    await waitFor(() => expect(result.current.pageResults.map((r) => r.book.id)).toEqual(['p1']));
    act(() => result.current.setSelection(['p1'], true));
    // A refresh of the same page shows p1 with a new candidate.
    hash = 'h2';
    act(() => result.current.refresh());
    await waitFor(() => expect(result.current.pageResults[0]?.candidate_hash).toBe('h2-p1'));
    act(() => result.current.setPage(2));
    await waitFor(() => expect(result.current.pageResults.map((r) => r.book.id)).toEqual(['p2']));
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['p1'] })
    );
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    expect(sentPins().p1).toMatchObject({ content_hash: 'h2-p1' });
  });

  // --- review round 3 (PR #3944) ------------------------------------------
  //
  // The first two began as the round-3 reviewer's repros ZZ-A and ZZ-B (which
  // asserted the bugs) and are inverted here; all were measured red first.

  const applyNow = (result: { current: MetadataLane }) =>
    act(async () =>
      result.current.dispatch({
        lane: 'metadata',
        type: 'applySelected',
        ids: [...result.current.selectedIds],
      })
    );

  it('a failed re-list keeps the selection and its list, says so, and the next click retries', async () => {
    const { result } = await selectAllUntickA2ThenNewGeneration();
    vi.mocked(api.getReviewMatchingIds).mockRejectedValueOnce(new Error('boom'));
    await applyNow(result);
    await waitFor(() =>
      expect(toast).toHaveBeenCalledWith(
        expect.stringMatching(
          /^Could not list the matching books again; your selection is unchanged/
        ),
        'error'
      )
    );
    expect(toast).not.toHaveBeenCalledWith(expect.stringMatching(/select all again/), 'warning');
    expect([...result.current.selectedIds].sort()).toEqual(['a1', 'a3']);
    // The next click re-lists (the default mock now answers) instead of
    // refusing the books as unpinned...
    await applyNow(result);
    await waitFor(() => expect(api.getReviewMatchingIds).toHaveBeenCalledTimes(3));
    await waitFor(() => expect(toast).toHaveBeenCalledWith(expect.anything(), 'info'));
    // ...and the one after applies the narrowed selection, never a2 or a4.
    await applyNow(result);
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    expect([...vi.mocked(api.batchApplyFromCache).mock.calls[0][0]].sort()).toEqual(['a1', 'a3']);
  });

  it('a re-list superseded by a Select all that fails does not leave the lane refusing', async () => {
    const { result } = await selectAllUntickA2ThenNewGeneration();
    vi.mocked(api.getReviewMatchingIds).mockImplementationOnce(() => new Promise(() => {}));
    await applyNow(result);
    await waitFor(() => expect(api.getReviewMatchingIds).toHaveBeenCalledTimes(2));
    vi.mocked(api.getReviewMatchingIds).mockRejectedValueOnce(new Error('x'));
    act(() => result.current.selectAllMatching());
    await waitFor(() =>
      expect(toast).toHaveBeenCalledWith('Could not list the matching books.', 'error')
    );
    toast.mockClear();
    // The hung re-list no longer holds the guard: this click re-lists...
    await applyNow(result);
    expect(toast).not.toHaveBeenCalledWith(
      expect.stringMatching(/still being listed again/),
      'warning'
    );
    await waitFor(() => expect(api.getReviewMatchingIds).toHaveBeenCalledTimes(4));
    await waitFor(() => expect(toast).toHaveBeenCalledWith(expect.anything(), 'info'));
    // ...and the next one applies.
    await applyNow(result);
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    expect([...vi.mocked(api.batchApplyFromCache).mock.calls[0][0]].sort()).toEqual(['a1', 'a3']);
  });

  it('a second click while the re-list is out is refused without another request', async () => {
    const { result } = await selectAllUntickA2ThenNewGeneration();
    let answer: (v: api.ReviewMatchingIds) => void = () => {};
    vi.mocked(api.getReviewMatchingIds).mockImplementationOnce(
      () =>
        new Promise<api.ReviewMatchingIds>((r) => {
          answer = r;
        })
    );
    await applyNow(result);
    await waitFor(() => expect(api.getReviewMatchingIds).toHaveBeenCalledTimes(2));
    toast.mockClear();
    await applyNow(result);
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/still being listed again/),
      'warning'
    );
    expect(api.getReviewMatchingIds).toHaveBeenCalledTimes(2);
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    await act(async () =>
      answer({ ids: ['a1', 'a3'], total: 2, generation: 'g2', pins: pinsOf(['a1', 'a3']) })
    );
    await applyNow(result);
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
  });

  it('a Clear during the re-list drops the list it returns and shows no count', async () => {
    const { result } = await selectAllUntickA2ThenNewGeneration();
    let answer: (v: api.ReviewMatchingIds) => void = () => {};
    vi.mocked(api.getReviewMatchingIds).mockImplementationOnce(
      () =>
        new Promise<api.ReviewMatchingIds>((r) => {
          answer = r;
        })
    );
    await applyNow(result);
    await waitFor(() => expect(api.getReviewMatchingIds).toHaveBeenCalledTimes(2));
    act(() => result.current.clearSelection());
    toast.mockClear();
    await act(async () =>
      answer({
        ids: ['a1', 'a2', 'a3', 'a4'],
        total: 4,
        generation: 'g2',
        pins: pinsOf(['a1', 'a2', 'a3', 'a4']),
      })
    );
    expect(result.current.selectedIds.size).toBe(0);
    expect(toast).not.toHaveBeenCalledWith(expect.anything(), 'info');
    // No list is held: ticking a1 and applying it does not consult one.
    expect(result.current.allMatchingSelected).toBe(false);
  });

  it('a book that joined and was ticked by hand during the re-list is not counted as joined', async () => {
    const { result } = await selectAllUntickA2ThenNewGeneration();
    let answer: (v: api.ReviewMatchingIds) => void = () => {};
    vi.mocked(api.getReviewMatchingIds).mockImplementationOnce(
      () =>
        new Promise<api.ReviewMatchingIds>((r) => {
          answer = r;
        })
    );
    await applyNow(result);
    await waitFor(() => expect(api.getReviewMatchingIds).toHaveBeenCalledTimes(2));
    act(() => result.current.setSelection(['a4'], true));
    toast.mockClear();
    await act(async () =>
      answer({
        ids: ['a1', 'a2', 'a3', 'a4'],
        total: 4,
        generation: 'g2',
        pins: pinsOf(['a1', 'a2', 'a3', 'a4']),
      })
    );
    expect(toast).toHaveBeenCalledWith(expect.stringMatching(/selection is unchanged/), 'info');
    expect(toast).not.toHaveBeenCalledWith(expect.stringMatching(/joined/), 'info');
  });

  it('a selected row the session hid is not counted as seen on screen', async () => {
    armApply();
    const ids = ['a1', 'a2', 'a3'];
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 3, 'g1'));
    vi.mocked(api.getReviewMatchingIds).mockResolvedValue({
      ids,
      total: 3,
      generation: 'g1',
      pins: pinsOf(ids),
    });
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    // a2 is skipped and hidden by Hide skipped before anything is selected.
    act(() => result.current.setFilters({ hideSkipped: true }));
    act(() => result.current.dispatch({ lane: 'metadata', type: 'skip', id: 'a2' }));
    await waitFor(() => expect(result.current.pageResults.map((r) => r.book.id)).toEqual(['a1']));
    act(() => result.current.selectAllMatching());
    await waitFor(() => expect(result.current.selectedIds.size).toBe(3));
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['a1', 'a2'], 3, 'g2'));
    const before = vi.mocked(api.getReviewPage).mock.calls.length;
    act(() => result.current.refresh());
    await waitFor(() =>
      expect(vi.mocked(api.getReviewPage).mock.calls.length).toBeGreaterThan(before)
    );
    await waitFor(() => expect(result.current.loading).toBe(false));
    toast.mockClear();
    // a2 was never shown, so its only pin is the list's: the stale list is refused.
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['a2'] })
    );
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^The queue changed after you selected all/),
      'warning'
    );
  });

  it('after a failed page fetch a bulk action says the page did not load', async () => {
    armApply();
    vi.mocked(api.getReviewPage).mockResolvedValueOnce(pageOf(['a1'], 1, 'g1'));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    vi.mocked(api.getReviewPage).mockRejectedValueOnce(
      Object.assign(new Error('Failed to load the review page'), { status: 500 })
    );
    act(() => result.current.setFilters({ confidenceThreshold: 999 }));
    await waitFor(() => expect(result.current.error).toBe('Failed to load the review page'));
    toast.mockClear();
    await act(async () =>
      result.current.dispatch({ lane: 'metadata', type: 'applySelected', ids: ['a1'] })
    );
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    expect(toast).toHaveBeenCalledWith(
      expect.stringMatching(/^The page for the current filters did not load/),
      'warning'
    );
  });

  it('does not send a Title pattern its own compiler rejects', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(pageOf(['b1']));
    const { result } = renderHook(() => useMetadataLane(toast));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.setFilters({ titleFilter: 'title:/(?=x)/' }));
    await act(async () => {
      await new Promise((r) => setTimeout(r, 300));
    });
    expect(result.current.titleFilterError).toBeTruthy();
    for (const call of vi.mocked(api.getReviewPage).mock.calls) {
      expect(call[0].q).toBeUndefined();
    }
  });
});

describe('reviewQueryFor: transcription runtime check', () => {
  const filters = {
    sourceFilter: null,
    titleFilter: '',
    hideApplied: false,
    hideRejected: false,
    hideNoMatch: false,
    matchLanguage: false,
    onlyTranscriptionRuntimeFlagged: false,
    ...reviewLevelFilters('off'),
  };
  const input = (onlyTranscriptionRuntimeFlagged: boolean) => ({
    filters: { ...filters, onlyTranscriptionRuntimeFlagged },
    chip: null,
    title: '',
    skipped: [],
    ungrouped: [],
  });

  it('sends transcription_runtime_flagged only when the switch is on', () => {
    expect(reviewQueryFor(input(true)).transcription_runtime_flagged).toBe(true);
    expect(reviewQueryFor(input(false)).transcription_runtime_flagged).toBeUndefined();
  });
});
