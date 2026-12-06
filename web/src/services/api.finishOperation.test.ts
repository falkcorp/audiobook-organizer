// file: web/src/services/api.finishOperation.test.ts
// version: 2.0.0
// guid: 91c4e7a2-5d38-4f0b-b6a9-3e82d1f75c04
// last-edited: 2026-12-06

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError, finishOperation, retryOperation } from './api';
import {
  coreProblemResponse,
  coreRunResponse,
  requestJson,
  requestMethod,
  requestUrl,
} from '../test/coreRuns';

const mockFetch = vi.fn();

describe('finishOperation', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });
  afterEach(() => {
    mockFetch.mockReset();
  });

  it('records the finish decision on the run and returns it re-queued', async () => {
    mockFetch.mockResolvedValueOnce(
      coreRunResponse('op-dark-knight', 'queued', { kind: 'books.dedup.full-scan' })
    );
    const res = await finishOperation('op-dark-knight');
    expect(res).toEqual({
      id: 'op-dark-knight',
      def_id: 'dedup.full-scan',
      status: 'queued',
      mode: 'finish_only',
    });
    const [input] = mockFetch.mock.calls[0]!;
    expect(new URL(requestUrl(input)).pathname).toBe(
      '/api/core/v1/tasks/runs/op-dark-knight/decide'
    );
    expect(requestMethod(input)).toBe('POST');
    expect(await requestJson(input)).toEqual({ decision: 'finish' });
  });

  it('escapes the id in the path', async () => {
    mockFetch.mockResolvedValueOnce(coreRunResponse('a/b', 'queued'));
    await finishOperation('a/b');
    expect(requestUrl(mockFetch.mock.calls[0]![0])).toContain('/runs/a%2Fb/decide');
  });

  it('surfaces a refusal as an ApiError carrying the status', async () => {
    mockFetch.mockResolvedValueOnce(coreProblemResponse(409, 'the run is not awaiting a decision'));
    const err = await finishOperation('op-x').catch((e) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err.status).toBe(409);
    expect(err.message).toBe('the run is not awaiting a decision');
  });
});

describe('retryOperation', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });
  afterEach(() => {
    mockFetch.mockReset();
  });

  it('resumes a run that awaits a decision, in place', async () => {
    mockFetch
      .mockResolvedValueOnce(coreRunResponse('r1', 'interrupted_ask', { kind: 'books.dedup.full-scan' }))
      .mockResolvedValueOnce(coreRunResponse('r1', 'queued', { kind: 'books.dedup.full-scan' }));
    const res = await retryOperation('r1');
    expect(res).toEqual({ id: 'r1', def_id: 'dedup.full-scan', status: 'queued', mode: 'resumed_in_place' });
    expect(await requestJson(mockFetch.mock.calls[1]![0])).toEqual({ decision: 'resume' });
  });

  it.each(['failed', 'canceled', 'interrupted_restart'])(
    'refuses a %s run without starting anything',
    async (status) => {
      mockFetch.mockResolvedValueOnce(coreRunResponse('r1', status));
      const err = await retryOperation('r1').catch((e) => e);
      expect(err).toBeInstanceOf(ApiError);
      expect(err.status).toBe(409);
      expect(mockFetch).toHaveBeenCalledTimes(1);
    }
  );
});
