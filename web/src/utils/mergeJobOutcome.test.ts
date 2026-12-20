// file: web/src/utils/mergeJobOutcome.test.ts
// guid: 0d4f7a2e-6c19-4b83-9e5a-2f8b1c6d3e07

import { describe, expect, it } from 'vitest';
import type { MergeJobResult } from '../services/api';
import { describeMergeJob } from './mergeJobOutcome';

const base: MergeJobResult = {
  scope: 'candidates',
  requested: 3,
  merged: 3,
  already_merged: 0,
  refused: 0,
  failed: 0,
  caches_cleared: true,
  verify: { checked: 3, gone: 3, stale_pairs_closed: 0 },
};

describe('describeMergeJob', () => {
  it('reports a clean merge with its proof', () => {
    const t = describeMergeJob({ operationId: 'r1', status: 'completed', result: base });
    expect(t.severity).toBe('success');
    expect(t.message).toBe('Merged 3 of 3 pairs. Checked: all 3 merged-away books are gone.');
  });

  it('names the first reason when pairs were refused', () => {
    const t = describeMergeJob({
      operationId: 'r1',
      status: 'completed',
      result: {
        ...base,
        merged: 1,
        refused: 2,
        failures: [{ candidate_id: 9, reason: 'same-path pair is review-queue-only' }],
        verify: { checked: 1, gone: 1, stale_pairs_closed: 2 },
      },
    });
    expect(t.severity).toBe('warning');
    expect(t.message).toContain(
      'Merged 1 of 3 pairs, 2 refused (same-path pair is review-queue-only)'
    );
    expect(t.message).toContain('2 leftover pairs closed');
  });

  it('says so when a merged-away book still reads live', () => {
    const t = describeMergeJob({
      operationId: 'r1',
      status: 'completed',
      result: {
        ...base,
        verify: { checked: 3, gone: 2, still_live: ['b'], stale_pairs_closed: 0 },
      },
    });
    expect(t.severity).toBe('warning');
    expect(t.message).toContain('1 of 3 still show as live books');
  });

  it('reports a failed run without a result', () => {
    const t = describeMergeJob({
      operationId: 'r1',
      status: 'failed',
      errorMessage: 'boom',
      result: null,
    });
    expect(t.severity).toBe('error');
    expect(t.message).toContain('failed: boom');
  });

  it('words a cluster merge by books', () => {
    const t = describeMergeJob({
      operationId: 'r1',
      status: 'completed',
      result: { ...base, scope: 'cluster', requested: 4, merged: 3 },
    });
    expect(t.message.startsWith('Merged 3 books into one')).toBe(true);
  });
});
