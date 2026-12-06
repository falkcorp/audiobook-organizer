// file: web/src/services/coreTasks.test.ts
// version: 1.0.0
// guid: b7e3c5a9-4f12-4d68-a0b3-9c1e8d2f6a47
// last-edited: 2026-12-06

// The core tasks client's requests and answers against a stubbed fetch.

import { afterEach, describe, expect, it, vi } from 'vitest';
import { coreJson, coreProblem, stubCoreFetch } from '../test/coreFetch';
import { coreRun } from '../test/coreRuns';
import {
  cancelRun,
  decideRun,
  discardRun,
  getRunLog,
  listSchedules,
  startDef,
  startKind,
  updateSchedule,
} from './coreTasks';
import { ApiError } from './apiError';

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('startDef', () => {
  it('starts the mapped kind with the mode out of params and an Idempotency-Key', async () => {
    const seen: Request[] = [];
    const { calls } = stubCoreFetch({
      'POST /tasks/definitions/books.dedup.run-all/runs': () => {
        return coreJson(coreRun('r1', 'queued', { kind: 'books.dedup.run-all', mode: 'preview' }), 202);
      },
    });
    const fetchMock = globalThis.fetch as unknown as ReturnType<typeof vi.fn>;
    const started = await startDef('dedup.run-all', { dry_run: true, scope: 'all' });
    seen.push(fetchMock.mock.calls[0]![0] as Request);

    expect(started).toMatchObject({ id: 'r1', kind: 'books.dedup.run-all', debounced: false, existing: false });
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
      'POST /tasks/definitions/books.repairs.orphan-files/runs': coreJson(coreRun('p1', 'queued'), 202),
    });
    await startDef('repairs.plan', { fixer_id: 'orphan-files' });
    expect(calls[0]!.body).toEqual({ mode: 'preview', params: { fixer_id: 'orphan-files' } });
  });

  it('turns a refusal into an ApiError with the problem detail', async () => {
    stubCoreFetch({
      'POST /tasks/definitions/books.library.scan/runs': coreProblem(403, 'forbidden', 'needs books:scan'),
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
