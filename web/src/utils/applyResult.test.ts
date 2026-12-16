// file: web/src/utils/applyResult.test.ts
// guid: ddf5d022-4bc0-406a-b65b-e314b6ceb755

import { describe, expect, it } from 'vitest';
import { describeApplyResult, isBatchApplyRun, parseApplyResult } from './applyResult';

const PROD =
  'complete: applied 0 of 99 (owner-reviewed over the certainty gate 0, refused by certainty gate 9, reviewed candidate changed since it was shown 90, marked no match 0, already applied 0, write-back failed 0, gate unavailable 0, kept user-locked fields on 0, sibling-part index could not read 0 books)';

describe('parseApplyResult', () => {
  it('reads the counts and keeps only non-zero reasons', () => {
    expect(parseApplyResult(PROD)).toEqual({
      applied: 0,
      total: 99,
      reasons: [
        { label: 'refused by certainty gate', count: 9 },
        { label: 'reviewed candidate changed since it was shown', count: 90 },
      ],
    });
  });

  it('reads a trailing "N books" count', () => {
    const r = parseApplyResult('complete: applied 3 of 3 (sibling-part index could not read 2 books)');
    expect(r?.reasons).toEqual([{ label: 'sibling-part index could not read', count: 2 }]);
  });

  it('is null for a message that is not an apply summary', () => {
    expect(parseApplyResult('starting metadata apply')).toBeNull();
    expect(parseApplyResult(null)).toBeNull();
  });
});

describe('describeApplyResult', () => {
  it('names the result and the reasons', () => {
    expect(describeApplyResult(parseApplyResult(PROD)!)).toBe(
      'Applied 0 of 99 — refused by certainty gate: 9; reviewed candidate changed since it was shown: 90'
    );
  });
});

describe('isBatchApplyRun', () => {
  it('matches the def id and the native kind', () => {
    expect(isBatchApplyRun({ def_id: 'metadata.batch-apply-cached' })).toBe(true);
    expect(isBatchApplyRun({ kind: 'books.metadata.batch-apply-cached' })).toBe(true);
    expect(isBatchApplyRun({ def_id: 'library.scan' })).toBe(false);
  });
});
