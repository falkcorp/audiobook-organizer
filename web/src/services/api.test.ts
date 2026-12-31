// file: web/src/services/api.test.ts
// guid: 0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d

import { vi, describe, it, expect, beforeEach, afterEach } from 'vitest';
import {
  coreJsonResponse,
  coreProblemResponse,
  coreRun,
  requestUrl,
} from '../test/coreRuns';
import {
  getOperationTimeline,
  importFolder,
  isOperationTerminal,
  getImportPaths,
  addImportPath,
  addImportPathDetailed,
  removeImportPath,
  batchWriteBackMetadata,
  batchFetchCandidates,
  getMaintenanceWindowStatus,
  getRegisteredTasks,
  goDurationMinutes,
  getBooksByAuthor,
  AUTHOR_BOOKS_PAGE_SIZE,
} from './api';

const mockFetch = vi.fn();

describe('api import paths', () => {
  beforeEach(() => {
    // Allow overriding fetch in tests
    global.fetch = mockFetch as unknown as typeof fetch;
  });

  afterEach(() => {
    mockFetch.mockReset();
  });

  it('getImportPaths returns import paths list', async () => {
    mockFetch.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          data: {
            import_paths: [
              {
                id: 1,
                path: '/tmp',
                name: 'Tmp',
                enabled: true,
                created_at: 'now',
                book_count: 0,
              },
            ],
          },
        }),
        {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }
      )
    );

    const paths = await getImportPaths();
    expect(paths).toEqual([
      {
        id: 1,
        path: '/tmp',
        name: 'Tmp',
        enabled: true,
        created_at: 'now',
        book_count: 0,
      },
    ]);
    expect(mockFetch).toHaveBeenCalledWith('/api/v1/import-paths', expect.any(Object));
  });

  it('addImportPath returns created import path', async () => {
    mockFetch.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          data: {
            import_path: {
              id: 2,
              path: '/new',
              name: 'New',
              enabled: true,
              created_at: 'now',
              book_count: 0,
            },
          },
        }),
        {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }
      )
    );

    const created = await addImportPath('/new', 'New');
    expect(created.path).toBe('/new');
    expect(mockFetch).toHaveBeenCalledWith(
      '/api/v1/import-paths',
      expect.any(Object)
    );
  });

  it('addImportPathDetailed returns detailed response', async () => {
    mockFetch.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          data: {
            import_path: {
              id: 3,
              path: '/detailed',
              name: 'Detailed',
              enabled: true,
              created_at: 'now',
              book_count: 0,
            },
            scan_operation_id: 'op-1',
          },
        }),
        {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }
      )
    );

    const detailed = await addImportPathDetailed('/detailed', 'Detailed');
    expect(detailed.importPath.id).toBe(3);
    expect(detailed.scan_operation_id).toBe('op-1');
  });

  it('removeImportPath calls delete endpoint', async () => {
    mockFetch.mockResolvedValueOnce(new Response(null, { status: 200 }));

    await removeImportPath(4);
    expect(mockFetch).toHaveBeenCalledWith('/api/v1/import-paths/4', expect.objectContaining({ method: 'DELETE' }));
  });

  it('batchWriteBackMetadata posts book ids and rename flag', async () => {
    mockFetch.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          data: {
            written: 2,
            written_files: 3,
            renamed: 1,
            failed: 0,
            errors: [],
          },
        }),
        {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }
      )
    );

    const response = await batchWriteBackMetadata(['id-1', 'id-2'], true);
    expect(response.written).toBe(2);
    expect(response.renamed).toBe(1);
    expect(mockFetch).toHaveBeenCalledWith('/api/v1/audiobooks/batch-write-back', expect.objectContaining({
      method: 'POST',
      body: JSON.stringify({ book_ids: ['id-1', 'id-2'], organize: true, force: false }),
    }));
  });
});

describe('isOperationTerminal', () => {
  // The exhaustive list of statuses the v2 registry can write, taken from
  // internal/operations/registry/legacy_op_status.go. Restated here on purpose:
  // this is the frontend's claim about the backend's vocabulary, and the two
  // drifting apart is the defect these tests exist to catch. The poller does
  // not crash when they disagree — it spins at 1s forever while the UI shows
  // the operation still running.
  const terminal = [
    'completed',
    'failed',
    'canceled',
    'interrupted',
    'interrupted_ask',
    'interrupted_dropped',
    'interrupted_quiesced',
    'interrupted_restart',
  ];
  const nonTerminal = ['queued', 'running', 'interrupting'];

  it.each(terminal)('treats %s as terminal', (status) => {
    expect(isOperationTerminal(status)).toBe(true);
  });

  it.each(nonTerminal)('treats %s as not terminal', (status) => {
    expect(isOperationTerminal(status)).toBe(false);
  });

  it('does not mistake the transitional interrupting state for interrupted', () => {
    // The prefix rule is only safe because 'interrupting' does not start with
    // 'interrupted'. If a future status did, the rule would need revisiting.
    expect('interrupting'.startsWith('interrupted')).toBe(false);
  });

  it('accepts a status variant it has never been told about', () => {
    // The point of matching the prefix rather than a list: the registry mints
    // one interrupted_<policy> status per resume policy, and a hardcoded list
    // hangs the poller the day a policy is added. OP_V2_TERMINAL had exactly
    // this bug — it omitted interrupted_quiesced, the default for three of the
    // four policies.
    expect(isOperationTerminal('interrupted_some_future_policy')).toBe(true);
  });

  it('rejects the misspelling that caused the original hang', () => {
    // The backend mints 'canceled'; the poller waited for 'cancelled'. Asserting
    // the wrong spelling is NOT terminal keeps anyone from "fixing" the drift by
    // teaching the frontend to accept both and leaving the mismatch in place.
    expect(isOperationTerminal('cancelled')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// batchFetchCandidates: the envelope hop
// ---------------------------------------------------------------------------
//
// This suite exists because the component-level test could not catch the bug it
// was written to guard. `ReviewWorkspace.refetchStale.test.tsx` does
// `vi.mock('../../services/api')`, so the real `batchFetchCandidates` never runs
// there -- the fixture stands in for the function at its own boundary and
// asserts nothing about how that function reads the wire.
//
// The defect: a bare `return response.json()` behind a FLAT declared return
// type handed callers the whole `{data:{...}}` envelope. `operation_id` was
// therefore ALWAYS undefined, and all three callers' `if (!resp.operation_id)`
// guard fired on every SUCCESSFUL fetch, showing an "already being fetched"
// toast for an operation the server had in fact enqueued. It also made
// `withOptimisticOperation` pick no id and silently drop its bell placeholder.
//
// These tests drive the real function against a real enveloped Response, which
// is the only level at which that bug is observable.
describe('batchFetchCandidates envelope unwrapping', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });

  afterEach(() => {
    mockFetch.mockReset();
  });

  function enveloped(inner: unknown, status = 200) {
    return new Response(JSON.stringify({ data: inner }), {
      status,
      headers: { 'Content-Type': 'application/json' },
    });
  }

  // The regression gate. Fails against the pre-fix `return response.json()`,
  // which resolved to `{data:{...}}` and left operation_id undefined.
  it('unwraps the data envelope so operation_id reaches the caller', async () => {
    mockFetch.mockResolvedValueOnce(
      enveloped(
        { operation_id: 'op-1', total_books: 2, message: 'metadata candidate fetch started' },
        202
      )
    );

    const resp = await batchFetchCandidates({ book_ids: ['a', 'c'] });

    expect(resp.operation_id).toBe('op-1');
    expect(resp.total_books).toBe(2);
    // The envelope must not survive into the caller's view of the response.
    expect(resp).not.toHaveProperty('data');
  });

  // The property the three callers actually branch on, stated the way they
  // state it, so a future regression reads as the user-visible symptom rather
  // than as a shape mismatch.
  it('makes the started response pass the callers "did it start" guard', async () => {
    mockFetch.mockResolvedValueOnce(enveloped({ operation_id: 'op-1', total_books: 1 }, 202));

    const resp = await batchFetchCandidates({ book_ids: ['a'] });

    expect(Boolean(resp.operation_id)).toBe(true);
  });

  // The other side of that guard: the server really does decline sometimes, and
  // it says so with an EMPTY STRING rather than by omitting the key. The
  // "already being fetched" toast is correct here and must still fire.
  it('preserves the empty operation_id the server sends when it declines to start', async () => {
    mockFetch.mockResolvedValueOnce(
      enveloped({
        operation_id: '',
        book_count: 0,
        skipped: 3,
        message: 'All 3 books are already being fetched in another operation',
      })
    );

    const resp = await batchFetchCandidates({ book_ids: ['a', 'b', 'c'] });

    expect(resp.operation_id).toBe('');
    expect(Boolean(resp.operation_id)).toBe(false);
    expect(resp.skipped).toBe(3);
    expect(resp.message).toMatch(/already being fetched/);
  });

  // `body.data ?? body` rather than `body.data`: the caller branches on a
  // field's PRESENCE, so a response that arrives unwrapped should degrade to
  // working rather than to a false-positive toast.
  it('falls back to the body when a response arrives unwrapped', async () => {
    mockFetch.mockResolvedValueOnce(
      new Response(JSON.stringify({ operation_id: 'op-flat' }), {
        status: 202,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    const resp = await batchFetchCandidates({ book_ids: ['a'] });

    expect(resp.operation_id).toBe('op-flat');
  });
});

// The window's status is assembled from two reads now that the tasks flip
// deleted GET /maintenance-window/status: its settings from GET /api/v1/config
// (`maintenance`) and its runs from core's task routes (core.window.nightly).
describe('getMaintenanceWindowStatus', () => {
  function route(runs: unknown[], maintenance: unknown) {
    mockFetch.mockImplementation(async (input: unknown) => {
      const url = requestUrl(input);
      if (url.includes('/api/core/v1/tasks/runs')) return coreJsonResponse({ runs });
      if (url.includes('/api/v1/config'))
        return coreJsonResponse({
          data: {
            generation: 1,
            keys: Object.entries(maintenance as Record<string, unknown>).map(([k, v]) => ({
              name: `maintenance.${k}`,
              class: 'k',
              value: v,
            })),
          },
        });
      return coreJsonResponse({}, 404);
    });
  }

  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });

  afterEach(() => {
    mockFetch.mockReset();
  });

  it('reads the hours from config and the last run from core', async () => {
    route(
      [
        coreRun('w2', 'completed', { kind: 'core.window.nightly', finished: '2026-12-05T03:10:00Z' }),
        coreRun('w1', 'completed', { kind: 'core.window.nightly', finished: '2026-12-04T03:00:00Z' }),
      ],
      { enabled: true, window_start: 2, window_end: 5 }
    );

    const status = await getMaintenanceWindowStatus();

    expect(status).toMatchObject({
      enabled: true,
      window_start: 2,
      window_end: 5,
      last_run_date: '2026-12-05T03:10:00Z',
      currently_running: false,
    });
    expect(new Date(status.next_run_estimate).getMinutes()).toBe(0);
    const runsCall = mockFetch.mock.calls
      .map((c) => requestUrl(c[0]))
      .find((u) => u.includes('/tasks/runs'))!;
    expect(new URL(runsCall).searchParams.getAll('kind')).toEqual(['core.window.nightly']);
  });

  it('reports a queued or running window as running', async () => {
    route([coreRun('w3', 'running', { kind: 'core.window.nightly' })], {
      enabled: false,
      window_start: 1,
      window_end: 4,
    });

    const status = await getMaintenanceWindowStatus();

    expect(status.enabled).toBe(false);
    expect(status.currently_running).toBe(true);
    expect(status.last_run_date).toBe('');
  });
});

// The Maintenance tab's task list is core's schedules plus the last week's runs.
describe('getRegisteredTasks', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });

  afterEach(() => {
    mockFetch.mockReset();
  });

  it('lists each schedule with its interval, window membership and runs', async () => {
    mockFetch.mockImplementation(async (input: unknown) => {
      const url = requestUrl(input);
      if (url.includes('/tasks/schedules'))
        return coreJsonResponse({
          schedules: [
            {
              kind: 'books.library.scan',
              title: 'Library scan',
              config_key: 'k1',
              schedule: { enabled: true, every: '1h30m0s', window: 'nightly' },
            },
            {
              kind: 'books.audible.sync-check',
              title: 'Audible check',
              config_key: 'k2',
              schedule: { enabled: false, daily_at: '03:00' },
              locked_by: 'env ABO_X',
            },
            { kind: 'core.window.nightly', title: 'Nightly', config_key: 'k3', schedule: { enabled: true } },
          ],
        });
      if (url.includes('/tasks/timeline'))
        return coreJsonResponse({
          runs: [
            coreRun('a', 'completed', { finished: '2026-12-05T01:00:00Z' }),
            coreRun('b', 'completed', { finished: '2026-12-06T01:00:00Z' }),
            coreRun('c', 'running', { kind: 'books.audible.sync-check' }),
          ],
        });
      return coreJsonResponse({}, 404);
    });

    const tasks = await getRegisteredTasks();

    expect(tasks).toEqual([
      {
        name: 'books.library.scan',
        description: 'Library scan',
        category: 'library',
        enabled: true,
        interval_minutes: 90,
        daily_at: undefined,
        run_in_maintenance_window: true,
        window_priority: 50,
        last_run: '2026-12-06T01:00:00Z',
        is_running: false,
        locked_by: undefined,
      },
      {
        name: 'books.audible.sync-check',
        description: 'Audible check',
        category: 'sync',
        enabled: false,
        interval_minutes: 0,
        daily_at: '03:00',
        run_in_maintenance_window: false,
        window_priority: 50,
        last_run: undefined,
        is_running: true,
        locked_by: 'env ABO_X',
      },
    ]);
  });

  it.each([
    ['the only start is held', { window: 'nightly' }, { window_open: false }, 'all'],
    ['both starts are held', { every: '1h', window: 'nightly' }, { timer_open: false, window_open: false }, 'all'],
    ['the window is held, the timer is not', { every: '1h', window: 'nightly' }, { timer_open: true, window_open: false }, 'window'],
    ['the timer is held, the window is not', { daily_at: '03:00', window: 'nightly' }, { timer_open: false, window_open: true }, 'timer'],
    ['a start the schedule does not have is held', { every: '1h' }, { timer_open: true, window_open: false }, undefined],
    ['the server does not say', { every: '1h', window: 'nightly' }, {}, undefined],
    ['the schedule itself is off', { enabled: false, window: 'nightly' }, { window_open: false }, undefined],
  ])('held: %s', async (_name, schedule, open, want) => {
    mockFetch.mockImplementation(async (input: unknown) =>
      requestUrl(input).includes('/tasks/schedules')
        ? coreJsonResponse({
            schedules: [
              { kind: 'books.library.organize', title: 'Organize', config_key: 'k', schedule: { enabled: true, ...schedule }, ...open },
            ],
          })
        : coreJsonResponse({ runs: [] })
    );
    const [task] = await getRegisteredTasks();
    expect(task.held).toBe(want);
  });

  it('goDurationMinutes reads Go durations and refuses anything else', () => {
    expect(goDurationMinutes('24h0m0s')).toBe(1440);
    expect(goDurationMinutes('90m')).toBe(90);
    expect(goDurationMinutes('1h30m')).toBe(90);
    expect(goDurationMinutes('')).toBe(0);
    expect(goDurationMinutes('soon')).toBe(0);
  });
});

// getOperationTimeline used to catch everything and return [] — a 500 and a
// dead network both resolved to the same value as "no operations in the
// window", so every consumer rendered a down server as an idle one (WEB-05).
describe('getOperationTimeline failure handling', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });

  afterEach(() => {
    mockFetch.mockReset();
  });

  it('rejects on a non-2xx response instead of resolving to an empty list', async () => {
    mockFetch.mockResolvedValueOnce(coreProblemResponse(500, 'timeline store unavailable', 'internal'));

    await expect(getOperationTimeline()).rejects.toMatchObject({
      message: 'timeline store unavailable',
      status: 500,
    });
  });

  it('rejects on a network failure instead of resolving to an empty list', async () => {
    mockFetch.mockRejectedValueOnce(new TypeError('Failed to fetch'));

    await expect(getOperationTimeline()).rejects.toThrow('Failed to fetch');
  });

  it('still resolves the operations list on a 2xx', async () => {
    mockFetch.mockResolvedValueOnce(coreJsonResponse({ runs: [coreRun('op-1', 'completed')] }));

    const ops = await getOperationTimeline();
    expect(ops.map((o) => o.id)).toEqual(['op-1']);
  });
});

// A bare ?author_id=N listing is paginated server-side (default 50, max 1000
// per request). getBooksByAuthor feeds the author-merge popover, which must
// show EVERY book, so it has to walk the pages and read the `{ data: ... }`
// envelope the server actually sends.
describe('getBooksByAuthor paging', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });

  afterEach(() => {
    mockFetch.mockReset();
  });

  const page = (ids: string[], count: number) =>
    new Response(JSON.stringify({ data: { items: ids.map((id) => ({ id, title: id })), count } }), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    });
  const ids = (prefix: string, n: number) => Array.from({ length: n }, (_, i) => `${prefix}${i}`);
  const requestedParams = (call: number) => {
    const url = new URL(String(mockFetch.mock.calls[call][0]), 'http://localhost');
    return {
      path: url.pathname,
      author_id: url.searchParams.get('author_id'),
      limit: url.searchParams.get('limit'),
      offset: url.searchParams.get('offset'),
    };
  };

  it('walks every page until it has count rows', async () => {
    const total = AUTHOR_BOOKS_PAGE_SIZE + 3;
    mockFetch
      .mockResolvedValueOnce(page(ids('a', AUTHOR_BOOKS_PAGE_SIZE), total))
      .mockResolvedValueOnce(page(ids('b', 3), total));

    const books = await getBooksByAuthor(7);

    expect(books).toHaveLength(total);
    expect(new Set(books.map((b) => b.id)).size).toBe(total);
    expect(mockFetch).toHaveBeenCalledTimes(2);
    expect(requestedParams(0)).toEqual({
      path: '/api/v1/audiobooks',
      author_id: '7',
      limit: String(AUTHOR_BOOKS_PAGE_SIZE),
      offset: '0',
    });
    expect(requestedParams(1).offset).toBe(String(AUTHOR_BOOKS_PAGE_SIZE));
  });

  it('reads items from the data envelope (a single short page is one request)', async () => {
    mockFetch.mockResolvedValueOnce(page(['x1', 'x2'], 2));

    const books = await getBooksByAuthor(3);

    expect(books.map((b) => b.id)).toEqual(['x1', 'x2']);
    expect(mockFetch).toHaveBeenCalledTimes(1);
  });

  it('stops at count even when the last page is full', async () => {
    mockFetch.mockResolvedValueOnce(page(ids('a', AUTHOR_BOOKS_PAGE_SIZE), AUTHOR_BOOKS_PAGE_SIZE));

    const books = await getBooksByAuthor(1);

    expect(books).toHaveLength(AUTHOR_BOOKS_PAGE_SIZE);
    expect(mockFetch).toHaveBeenCalledTimes(1);
  });

  it('throws when a later page fails instead of returning a partial list', async () => {
    mockFetch
      .mockResolvedValueOnce(page(ids('a', AUTHOR_BOOKS_PAGE_SIZE), AUTHOR_BOOKS_PAGE_SIZE + 5))
      .mockResolvedValueOnce(new Response('boom', { status: 500 }));

    await expect(getBooksByAuthor(1)).rejects.toThrow();
  });

  it('keeps paging when the server returns fewer rows than requested', async () => {
    // A server whose per-request cap is below AUTHOR_BOOKS_PAGE_SIZE answers a
    // limit=1000 request with 500 rows. That is not the end of the list.
    const total = 1200;
    mockFetch
      .mockResolvedValueOnce(page(ids('a', 500), total))
      .mockResolvedValueOnce(page(ids('b', 500), total))
      .mockResolvedValueOnce(page(ids('c', 200), total));

    const books = await getBooksByAuthor(9);

    expect(books).toHaveLength(total);
    expect(new Set(books.map((b) => b.id)).size).toBe(total);
    expect(mockFetch).toHaveBeenCalledTimes(3);
    expect(requestedParams(1).offset).toBe('500');
    expect(requestedParams(2).offset).toBe('1000');
  });

  it('stops on an empty page when the server reports no count', async () => {
    const noCount = (items: string[]) =>
      new Response(JSON.stringify({ data: { items: items.map((id) => ({ id, title: id })) } }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    mockFetch.mockResolvedValueOnce(noCount(['x1', 'x2'])).mockResolvedValueOnce(noCount([]));

    const books = await getBooksByAuthor(4);

    expect(books.map((b) => b.id)).toEqual(['x1', 'x2']);
    expect(mockFetch).toHaveBeenCalledTimes(2);
  });

  it('throws instead of truncating when the page cap runs out before count', async () => {
    mockFetch.mockImplementation(() => Promise.resolve(page(ids('p', 10), 1_000_000)));

    await expect(getBooksByAuthor(2)).rejects.toThrow(/stopped after 100 pages/);
    expect(mockFetch).toHaveBeenCalledTimes(100);
  });
});

describe('importFolder', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });

  afterEach(() => {
    mockFetch.mockReset();
  });

  it('posts folder_path and organize, and returns the created book', async () => {
    const book = {
      id: 'b1',
      title: 'T',
      folder_path: '/d/T',
      file_count: 2,
      files: [],
      author_resolved: true,
    };
    mockFetch.mockResolvedValueOnce(
      new Response(JSON.stringify({ data: book }), {
        status: 201,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    await expect(importFolder('/d/T', true)).resolves.toEqual(book);
    const [url, init] = mockFetch.mock.calls[0];
    expect(String(url)).toContain('/import/folder');
    expect(init.method).toBe('POST');
    expect(JSON.parse(init.body)).toEqual({ folder_path: '/d/T', organize: true });
  });

  it("rejects with the server's message and code on a refusal", async () => {
    mockFetch.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: 'folder is held', code: 'FOLDER_HELD' }), {
        status: 409,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    await expect(importFolder('/d/T')).rejects.toMatchObject({
      message: 'folder is held',
      status: 409,
      data: { code: 'FOLDER_HELD' },
    });
  });
});
