// file: web/src/services/api.operationTimelineQuery.test.ts
// version: 2.0.0
// guid: 6b1f9d34-2c85-4a70-9e18-5d0a7c3f2b64
// last-edited: 2026-12-06
//
// getOperationTimeline builds a URL on core's task timeline
// (GET /api/core/v1/tasks/timeline). These tests assert on THAT URL.
//
// 🔴 WHY THIS FILE EXISTS, and why the assertion in useOperationsStore.test.ts
// is not enough. That suite does `vi.mock('../services/api')`, so it can only
// check the ARGUMENT the store passed in — the real function never runs and the
// query string is never built. It would keep passing if `from` were dropped
// from the URL entirely. So drive the REAL function against a stub fetch and
// read the URL it produced.
//
// What is being pinned: the operations list read as EMPTY after every server
// restart because this asked for a 15-minute window, and the timeline load
// REPLACES the whole operations map with that window.

import { vi, describe, it, expect, beforeEach, afterEach } from 'vitest';
import {
  getOperationTimeline,
  OPERATION_TIMELINE_LIMIT,
  OPERATION_TIMELINE_WINDOW_MINUTES,
} from './api';

function run(id: string, state = 'succeeded', kind = 'books.library.scan') {
  return {
    id,
    kind,
    mode: 'live',
    state,
    held: false,
    actor: {},
    trigger: 'manual',
    created: '2026-12-06T10:00:00Z',
    started: '2026-12-06T10:00:01Z',
    finished: state === 'running' ? undefined : '2026-12-06T10:01:00Z',
    done: 3,
    total: 7,
  };
}

/** A fetch that records each request URL and answers a timeline of `runs`. */
function capturingFetch(runs: unknown[] = []) {
  return vi.fn(async (input: RequestInfo | URL) => {
    void input;
    return new Response(JSON.stringify({ runs }), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    });
  });
}

function urlOf(fetchMock: ReturnType<typeof capturingFetch>): URL {
  expect(fetchMock).toHaveBeenCalledTimes(1);
  const input = fetchMock.mock.calls[0]![0];
  return new URL(input instanceof Request ? input.url : String(input), 'http://localhost');
}

describe('getOperationTimeline builds the core timeline query', () => {
  let fetchMock: ReturnType<typeof capturingFetch>;

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(new Date('2026-12-06T12:00:00Z'));
    fetchMock = capturingFetch();
    global.fetch = fetchMock as unknown as typeof fetch;
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('reads core’s timeline route', async () => {
    await getOperationTimeline();
    expect(urlOf(fetchMock).pathname).toBe('/api/core/v1/tasks/timeline');
  });

  it('defaults to a 24-hour window', async () => {
    await getOperationTimeline();
    // 24h, not 15m. This is the assertion the restart bug would have failed.
    expect(urlOf(fetchMock).searchParams.get('from')).toBe('2026-12-05T12:00:00.000Z');
    expect(OPERATION_TIMELINE_WINDOW_MINUTES).toBe(24 * 60);
  });

  it('sends an explicit limit', async () => {
    await getOperationTimeline();
    // Without one core applies its default of 100, under a busy day's volume.
    expect(urlOf(fetchMock).searchParams.get('limit')).toBe(String(OPERATION_TIMELINE_LIMIT));
  });

  it('honours an explicit window', async () => {
    await getOperationTimeline(60);
    expect(urlOf(fetchMock).searchParams.get('from')).toBe('2026-12-06T11:00:00.000Z');
  });

  it('warns when a full page came back (the list may be cut)', async () => {
    fetchMock = capturingFetch(
      Array.from({ length: OPERATION_TIMELINE_LIMIT }, (_, i) => run(`r${i}`))
    );
    global.fetch = fetchMock as unknown as typeof fetch;
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});

    await getOperationTimeline();

    expect(warn).toHaveBeenCalledTimes(1);
    expect(String(warn.mock.calls[0]![0])).toContain('truncated');
  });

  it('does not warn on a short result', async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    await getOperationTimeline();
    expect(warn).not.toHaveBeenCalled();
  });

  it('returns each run as the SPA’s operation row', async () => {
    fetchMock = capturingFetch([
      run('r1'),
      run('r2', 'awaiting_decision', 'core.storage.compact'),
      run('r3', 'running', 'books.library.scan-full'),
    ]);
    global.fetch = fetchMock as unknown as typeof fetch;

    const ops = await getOperationTimeline();
    expect(ops.map((o) => [o.id, o.def_id, o.status])).toEqual([
      ['r1', 'library.scan', 'completed'],
      ['r2', 'maintenance.db-optimize', 'interrupted_ask'],
      ['r3', 'library.scan', 'running'],
    ]);
    expect(ops[0]).toMatchObject({
      progress_current: 3,
      progress_total: 7,
      queued_at: '2026-12-06T10:00:00Z',
      completed_at: '2026-12-06T10:01:00Z',
      notify_level: 0,
    });
    expect(ops[1]!.can_finish).toBe(true);
  });

  it('throws on a failed read rather than answering an empty list', async () => {
    global.fetch = vi.fn(
      async () =>
        new Response(JSON.stringify({ status: 503, code: 'unavailable', detail: 'down' }), {
          status: 503,
          headers: { 'Content-Type': 'application/problem+json' },
        })
    ) as unknown as typeof fetch;
    await expect(getOperationTimeline()).rejects.toMatchObject({ status: 503 });
  });
});
