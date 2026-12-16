// file: web/src/services/coreTasks.test.ts
// guid: b7e3c5a9-4f12-4d68-a0b3-9c1e8d2f6a47

// The core tasks client's requests and answers against a stubbed fetch.

import { afterEach, describe, expect, it, vi } from 'vitest';
import { coreJson, coreProblem, stubCoreFetch } from '../test/coreFetch';
import { coreRun } from '../test/coreRuns';
import {
  cancelRun,
  decideRun,
  DIAGNOSTICS_SECTIONS_OF_CATEGORY,
  discardRun,
  downloadDiagnostics,
  getRunLog,
  getRunLogTail,
  runLogDownloadUrl,
  listSchedules,
  startDef,
  startDiagnostics,
  startKind,
  updateSchedule,
} from './coreTasks';
import { ApiError } from './apiError';
import { operationFromRun } from './api';
import type { TaskRunWire } from './coreTasks';

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('startDef', () => {
  it('starts the mapped kind with the mode out of params and an Idempotency-Key', async () => {
    const seen: Request[] = [];
    const { calls } = stubCoreFetch({
      'POST /tasks/definitions/books.dedup.run-all/runs': () => {
        return coreJson(
          coreRun('r1', 'queued', { kind: 'books.dedup.run-all', mode: 'preview' }),
          202
        );
      },
    });
    const fetchMock = globalThis.fetch as unknown as ReturnType<typeof vi.fn>;
    const started = await startDef('dedup.run-all', { dry_run: true, scope: 'all' });
    seen.push(fetchMock.mock.calls[0]![0] as Request);

    expect(started).toMatchObject({
      id: 'r1',
      kind: 'books.dedup.run-all',
      debounced: false,
      existing: false,
    });
    expect(calls[0]!.body).toEqual({ mode: 'preview', params: { scope: 'all' } });
    expect(seen[0]!.headers.get('Idempotency-Key')).toMatch(/^spa-[A-Za-z0-9_-]{8,}$/);
  });

  it('reports a start that folded into a queued run', async () => {
    stubCoreFetch({
      'POST /tasks/definitions/books.library.scan/runs': coreJson(coreRun('r0', 'queued'), 200),
    });
    expect(await startDef('library.scan', {})).toMatchObject({ id: 'r0', existing: true });
  });

  it('reports a debounced start with no run', async () => {
    stubCoreFetch({
      'POST /tasks/definitions/books.library.scan/runs': coreJson(
        { kind: 'books.library.scan', debounced: true },
        202
      ),
    });
    expect(await startDef('library.scan')).toEqual({
      id: '',
      kind: 'books.library.scan',
      debounced: true,
      existing: false,
    });
  });

  it('starts a repairs plan as a preview of the fixer’s kind', async () => {
    const { calls } = stubCoreFetch({
      'POST /tasks/definitions/books.repairs.orphan-files/runs': coreJson(
        coreRun('p1', 'queued'),
        202
      ),
    });
    await startDef('repairs.plan', { fixer_id: 'orphan-files' });
    expect(calls[0]!.body).toEqual({ mode: 'preview', params: { fixer_id: 'orphan-files' } });
  });

  it('turns a refusal into an ApiError with the problem detail', async () => {
    stubCoreFetch({
      'POST /tasks/definitions/books.library.scan/runs': coreProblem(
        403,
        'forbidden',
        'needs books:scan'
      ),
    });
    const err = await startKind('books.library.scan').catch((e) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err).toMatchObject({ status: 403, message: 'needs books:scan' });
  });
});

describe('run control', () => {
  it('cancels, discards and decides on the run routes', async () => {
    const { calls } = stubCoreFetch({
      'POST /tasks/runs/r1/cancel': coreJson(coreRun('r1', 'canceled')),
      'DELETE /tasks/runs/r1': () => new Response(null, { status: 204 }),
      'POST /tasks/runs/r1/decide': coreJson(coreRun('r1', 'queued')),
    });
    await cancelRun('r1');
    await discardRun('r1');
    const run = await decideRun('r1', 'resume');
    expect(calls.map((c) => `${c.method} ${c.path}`)).toEqual([
      'POST /tasks/runs/r1/cancel',
      'DELETE /tasks/runs/r1',
      'POST /tasks/runs/r1/decide',
    ]);
    expect(calls[2]!.body).toEqual({ decision: 'resume' });
    expect(run?.state).toBe('queued');
  });
});

describe('reads', () => {
  it('reads a log with a bounded limit', async () => {
    const { calls } = stubCoreFetch({
      'GET /tasks/runs/r1/log': coreJson({ lines: [{ at: 't', level: 'info', message: 'hi' }] }),
    });
    expect(await getRunLog('r1', 5000)).toEqual([{ at: 't', level: 'info', message: 'hi' }]);
    expect(calls[0]!.path).toBe('/tasks/runs/r1/log?limit=1000');
  });

  it('reads a log tail with its total and names the download route', async () => {
    const { calls } = stubCoreFetch({
      'GET /tasks/runs/r1/log': coreJson({
        lines: [{ at: 't', level: 'info', message: 'last' }],
        total: 4200,
      }),
    });
    expect(await getRunLogTail('r1', 5000)).toEqual({
      lines: [{ at: 't', level: 'info', message: 'last' }],
      total: 4200,
    });
    expect(calls[0]!.path).toBe('/tasks/runs/r1/log?tail=1000');
    expect(runLogDownloadUrl('r/1')).toBe('/api/core/v1/tasks/runs/r%2F1/log/download');
  });

  it("maps a run's notify to notify_level and prefers its error text to the reason token", () => {
    const run = (extra: Partial<TaskRunWire>): TaskRunWire => ({
      id: 'r',
      kind: 'books.library.scan',
      mode: 'live',
      state: 'succeeded',
      held: false,
      actor: {},
      trigger: 'manual',
      created: '2026-12-06T10:00:00Z',
      done: 0,
      total: 0,
      ...extra,
    });
    expect(operationFromRun(run({ notify: 'activity' })).notify_level).toBe(1);
    expect(operationFromRun(run({ notify: 'alert' })).notify_level).toBe(0);
    expect(
      operationFromRun(run({ state: 'failed', reason: 'failed', error: 'scan: disk full' }))
        .error_message
    ).toBe('scan: disk full');
    expect(operationFromRun(run({ state: 'failed', reason: 'failed' })).error_message).toBe(
      'failed'
    );
    expect(operationFromRun(run({ error: 'left over' })).error_message).toBeNull();
    // stopping reads as running, so the flag is what tells the bell a cancel landed.
    expect(operationFromRun(run({ state: 'stopping' }))).toMatchObject({ status: 'running', stopping: true });
    expect(operationFromRun(run({ state: 'running' })).stopping).toBe(false);
  });

  it('lists and patches schedules', async () => {
    const sched = {
      kind: 'books.library.scan',
      title: 'Library scan',
      config_key: 'modules.books.scheduler.schedules.library_scan',
      schedule: { enabled: true, every: '1h0m0s' },
    };
    const { calls } = stubCoreFetch({
      'GET /tasks/schedules': coreJson({ schedules: [sched] }),
      'PATCH /tasks/schedules/books.library.scan': coreJson(sched),
    });
    expect(await listSchedules()).toEqual([sched]);
    await updateSchedule('books.library.scan', { every: '30m', window: null });
    expect(calls[1]!.body).toEqual({ every: '30m', window: null });
  });
});

describe('diagnostics bundle', () => {
  it("starts a bundle of the category's sections and returns the run id", async () => {
    const { calls } = stubCoreFetch({
      'POST /diagnostics': coreJson({ run_id: 'run-hush' }, 202),
    });
    expect(await startDiagnostics('errors')).toBe('run-hush');
    expect(calls[0]!.body).toEqual({
      sections: [...DIAGNOSTICS_SECTIONS_OF_CATEGORY.errors!],
    });
    expect(DIAGNOSTICS_SECTIONS_OF_CATEGORY.errors).toEqual(
      expect.arrayContaining(['books.logs', 'books.operations'])
    );
  });

  it("keys the categories by the diagnostics page's ids", () => {
    expect(Object.keys(DIAGNOSTICS_SECTIONS_OF_CATEGORY).sort()).toEqual([
      'dedup',
      'errors',
      'general',
      'metadata',
    ]);
  });

  it('starts every section for general and for an unknown category', async () => {
    const { calls } = stubCoreFetch({
      'POST /diagnostics': coreJson({ run_id: 'run-all' }, 202),
    });
    await startDiagnostics('general');
    await startDiagnostics('no-such-category');
    expect(calls.map((c) => c.body)).toEqual([{}, {}]);
  });

  it('downloads the bundle as a blob and turns a refusal into an ApiError', async () => {
    stubCoreFetch({
      'GET /diagnostics/run-hush': () =>
        new Response('PK zip', { status: 200, headers: { 'Content-Type': 'application/zip' } }),
      'GET /diagnostics/run-early': coreProblem(409, 'bundle_not_ready', 'the bundle is not ready'),
    });
    const blob = await downloadDiagnostics('run-hush');
    expect(await blob.text()).toBe('PK zip');
    const err = await downloadDiagnostics('run-early').catch((e) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err).toMatchObject({ status: 409, message: 'the bundle is not ready' });
  });
});
