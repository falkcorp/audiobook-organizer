// file: web/src/components/layout/OperationsIndicator.result.test.tsx
// guid: 434d5c37-fe3d-49da-b6b6-a489260b1424

import { describe, expect, it } from 'vitest';
import { booksResultOf } from './OperationsIndicator';
import { runSummaryOf } from '../../utils/runSummary';

type Row = Parameters<typeof booksResultOf>[0];

function row(over: Partial<Row>): Row {
  return { id: 'r1', status: 'completed', message: '', ...over } as Row;
}

describe('runSummaryOf', () => {
  it('reads the summary core leaves on a finished run', () => {
    expect(runSummaryOf('complete: no update found (running v1)')).toBe(
      'No update found (running v1)'
    );
  });
  it('ignores a status line that is not a summary', () => {
    expect(runSummaryOf('The Way of Kings')).toBeNull();
    expect(runSummaryOf('complete: ')).toBeNull();
    expect(runSummaryOf(null)).toBeNull();
  });
});

describe('booksResultOf', () => {
  it('shows what a finished run did under a success chip', () => {
    expect(
      booksResultOf(
        row({ kind: 'core.updater.check', message: 'complete: no update found (running v1)' })
      )
    ).toEqual({
      label: 'success',
      tone: 'success',
      detail: 'No update found (running v1)',
    });
  });
  it('keeps the bulk apply count on the chip', () => {
    const r = booksResultOf(
      row({
        kind: 'books.metadata.batch-apply-cached',
        message: 'complete: applied 0 of 9 (partial book 9)',
      })
    );
    expect(r?.label).toBe('applied 0/9');
    expect(r?.tone).toBe('warning');
  });
  it('shows nothing extra for a run without a summary, a running run or a group', () => {
    expect(booksResultOf(row({ message: 'Book 7 of 9' }))).toBeNull();
    expect(booksResultOf(row({ status: 'running', message: 'complete: x' }))).toBeNull();
    expect(
      booksResultOf(row({ message: 'complete: x', group: { count: 3 } } as Partial<Row>))
    ).toBeNull();
  });
});
