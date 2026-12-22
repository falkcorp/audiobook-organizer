// file: web/src/components/review/evidence/pairReason.test.ts
// guid: 9d4b2e17-6a3c-4f85-b0e9-3c7a1f5d8e26

import { describe, expect, it } from 'vitest';
import type { DedupCandidate } from '../../../services/api';
import { explainPair, pairReason } from './pairReason';

function pair(over: Record<string, unknown> & { rules?: string[] }): DedupCandidate {
  const { rules = [], ...rest } = over;
  return {
    id: 1,
    entity_type: 'book',
    entity_a_id: 'A',
    entity_b_id: 'B',
    layer: 'exact',
    status: 'pending',
    created_at: '',
    updated_at: '',
    score_breakdown: {
      score: 0,
      signals: rules.map((rule) => ({ kind: 'exact_rule', rule, confidence: 0, raw: 0 })),
    },
    ...rest,
  } as unknown as DedupCandidate;
}

describe('explainPair', () => {
  it('names a title-only match and a doubled runtime, and does not blame the doubled side', () => {
    const e = explainPair(
      pair({
        rules: ['title_author'],
        book_a: { id: 'A', title: 'The Long Way Home', duration: 54260, format: 'mp3' },
        book_b: {
          id: 'B',
          title: 'The Long Way Home',
          duration: 27130,
          format: 'm4b',
          asin: 'B06XWW14Y4',
        },
      })
    );
    expect(e.why[0]).toMatch(/Same author and same title.*not the audio/);
    expect(e.why.join(' ')).toMatch(/A runs 15h 4m, exactly 2x B's 7h 32m/);
    expect(e.why.join(' ')).toMatch(/A is mp3, B is m4b/);
    expect(e.doubtful).toBe(false);
    expect(e.action).toMatch(/Suggested keep: B, because it has an ASIN/);
    expect(e.action).toMatch(/counting problem/);
  });

  it('says the same file is in both when the hashes match, even with a doubled length', () => {
    const e = explainPair(
      pair({
        rules: ['file_hash'],
        book_a: { id: 'A', title: 'X', duration: 3600, file_hash: 'h1' },
        book_b: { id: 'B', title: 'X', duration: 7200, file_hash: 'h1' },
      })
    );
    expect(e.why[0]).toMatch(/byte-identical file/);
    expect(e.why.join(' ')).toMatch(/B runs 2h 0m|B runs 2h/);
    expect(e.why.join(' ')).toMatch(/exactly 2x/);
  });

  it('flags a large non-multiple gap as doubtful', () => {
    const e = explainPair(
      pair({
        rules: ['title_author'],
        book_a: { id: 'A', title: 'X', duration: 3600 },
        book_b: { id: 'B', title: 'X', duration: 9000 },
      })
    );
    expect(e.doubtful).toBe(true);
    expect(e.action).toMatch(/Check before merging/);
  });

  it('explains two rows for one file', () => {
    const e = explainPair(
      pair({
        rules: ['title_author'],
        book_a: { id: 'A', title: 'X', duration: 3600, file_path: '/x.m4b' },
        book_b: { id: 'B', title: 'X', file_path: '/x.m4b' },
      })
    );
    expect(e.why.join(' ')).toMatch(/B's length is unknown/);
    expect(e.why.join(' ')).toMatch(/same file on disk/);
    expect(e.action).toMatch(/no audio is lost/);
  });

  it('leaves the pick to the server when it sent one', () => {
    const p = pair({
      rules: ['title_author'],
      book_a: { id: 'A', title: 'X', duration: 3600, asin: 'B1' },
      book_b: { id: 'B', title: 'X', duration: 3600 },
    });
    expect(explainPair(p).action).toMatch(/Suggested keep: A/);
    const side = { content: '', chapters: 0, chapter_source: 'n/a', files: 1, in_library: true, summary: '' };
    expect(explainPair({ ...p, keep: { side: 'b', keep_id: 'B', why: 'w', a: side, b: side } } as typeof p).action).toBe('');
  });

  it('doubts a pair the server says holds different books, whatever the stored lengths', () => {
    const p = pair({
      rules: ['title_author'],
      book_a: { id: 'A', title: 'X', duration: 3600 },
      book_b: { id: 'B', title: 'X', duration: 3600 },
    });
    const side = { content: '', chapters: 0, chapter_source: 'n/a', files: 1, in_library: true, summary: '' };
    const keep = { held: true, different_books: true, why: 'w', a: side, b: side };
    expect(explainPair(p).doubtful).toBe(false);
    const e = explainPair({ ...p, keep } as typeof p);
    expect(e.doubtful).toBe(true);
    expect(e.action).toMatch(/Not dupes/);
  });

  it('labels the rule instead of "exact"', () => {
    expect(pairReason(pair({ rules: ['isbn_asin'] }))).toBe('Shared ISBN/ASIN');
    expect(pairReason(pair({ rules: [] }))).toBe('Exact match (rule not recorded)');
  });
});
