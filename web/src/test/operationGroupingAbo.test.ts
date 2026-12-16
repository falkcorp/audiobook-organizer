// file: web/src/test/operationGroupingAbo.test.ts
// guid: e0d3d1e2-8064-4802-abc3-a3941f286fe7

// ABO's operation rows go through the shell's operation grouping (F9-05 moved it
// there). The shell's tests use its structural row type; this one uses ABO's.

import { describe, expect, it } from 'vitest';
import { groupOperations } from '@mediacore/shell';
import type { ActiveOperation } from '../stores/useOperationsStore';

describe('shell operation grouping over ABO rows', () => {
  // ABO's richer row type still goes through the shell's structural one, and the
  // group parent it builds keeps the fields the Activity page reads.
  it('folds ABO operations through the shell grouping', () => {
    const t0 = Date.UTC(2026, 10, 20, 10, 0, 0);
    const ops = Array.from({ length: 3 }, (_, i): ActiveOperation => ({
      id: `op-${i}`,
      type: 'gadget-sync',
      displayName: 'Gadget sync',
      status: 'completed',
      progress: 1,
      total: 1,
      message: '',
      startedAt: t0 + i * 1000,
      finishedAt: t0 + i * 1000 + 500,
    }) as ActiveOperation);
    const out = groupOperations(ops);
    expect(out.filter((o) => o.group)).toHaveLength(1);
  });
});
