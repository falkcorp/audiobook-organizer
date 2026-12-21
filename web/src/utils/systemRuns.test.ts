// file: web/src/utils/systemRuns.test.ts
// guid: edcb1537-3750-44fd-a025-de7fdda0fbee

import { describe, expect, it } from 'vitest';
import { isSystemRow, systemRunIds } from './systemRuns';

describe('systemRunIds', () => {
  it('marks activity-only runs nobody started as system runs', () => {
    const ids = systemRunIds([
      { id: 'health', notify_level: 1 },
      { id: 'apply', notify_level: 0 },
    ]);
    expect([...ids]).toEqual(['health']);
  });

  it("keeps a person's run's follow-on children out of the system set, however deep", () => {
    const ids = systemRunIds([
      { id: 'apply', notify_level: 0 },
      { id: 'child', notify_level: 1, parent_id: 'apply' },
      { id: 'grandchild', notify_level: 1, parent_id: 'child' },
      { id: 'nightly', notify_level: 1 },
      { id: 'nightly-child', notify_level: 1, parent_id: 'nightly' },
    ]);
    expect([...ids].sort()).toEqual(['nightly', 'nightly-child']);
  });

  it('treats a run whose parent is outside the window as a system run, and survives a parent cycle', () => {
    const ids = systemRunIds([
      { id: 'orphan', notify_level: 1, parent_id: 'gone' },
      { id: 'a', notify_level: 1, parent_id: 'b' },
      { id: 'b', notify_level: 1, parent_id: 'a' },
    ]);
    expect([...ids].sort()).toEqual(['a', 'b', 'orphan']);
  });
});

describe('isSystemRow', () => {
  const ids = new Set(['health-1', 'health-2', 'health-3']);
  it('reads a group row by its members', () => {
    expect(
      isSystemRow({ id: 'group:x', group: { memberIds: ['health-1', 'health-2'] } }, ids)
    ).toBe(true);
    expect(isSystemRow({ id: 'group:y', group: { memberIds: ['apply-1'] } }, ids)).toBe(false);
  });
  it('reads a real row by its id', () => {
    expect(isSystemRow({ id: 'health-3' }, ids)).toBe(true);
    expect(isSystemRow({ id: 'apply-1' }, ids)).toBe(false);
  });
});
