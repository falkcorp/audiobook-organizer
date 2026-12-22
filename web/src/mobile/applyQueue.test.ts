// file: web/src/mobile/applyQueue.test.ts
// guid: 7a3c5e91-0d4b-4f26-b8e7-6c2f1a9d3b58

import { describe, expect, it } from 'vitest';
import type { CandidateResult } from '../services/api';
import { explainMatch, replaceableAuthors } from './applyQueue';

function row(book: Record<string, unknown>, cand: Record<string, unknown>): CandidateResult {
  return {
    status: 'matched',
    book: {
      id: 'b1',
      title: 'The Long Way Home',
      author: 'Rachel Spangler',
      file_path: '/x',
      ...book,
    },
    candidate: {
      title: 'The Long Way Home',
      author: 'Rachel Spangler',
      source: 'audible',
      score: 92,
      ...cand,
    },
  } as unknown as CandidateResult;
}

describe('explainMatch', () => {
  it('confirms a match whose ASIN and runtime agree', () => {
    const e = explainMatch(
      row(
        { asin: 'B06XWW14Y4', duration_seconds: 27130 },
        { asin: 'B06XWW14Y4', duration_sec: 27120, narrator: 'Melody' }
      )
    );
    expect(e.why.join(' ')).toMatch(/Same ASIN the book already carries/);
    expect(e.why.join(' ')).toMatch(/Runtimes agree/);
    expect(e.caution).toBe(false);
    expect(e.action).toMatch(/fills narrator/);
    expect(e.action).toMatch(/The ASIN and the runtime agree/);
  });

  it('explains a doubled book runtime instead of only flagging it', () => {
    const e = explainMatch(row({ duration_seconds: 54260 }, { duration_sec: 27120 }));
    expect(e.caution).toBe(true);
    expect(e.why.join(' ')).toMatch(/exactly 2x the match/);
  });

  it('does not claim the match is confirmed when the runtime is unknown', () => {
    const e = explainMatch(row({}, {}));
    expect(e.why.join(' ')).toMatch(/could not confirm/);
    expect(e.action).toMatch(/compare the fields/);
  });

  it('says how the match was found', () => {
    const e = explainMatch(
      row({}, { search_query_source: 'transcribed_title', search_query: 'Long Way Home' })
    );
    expect(e.why[0]).toMatch(/by searching the title spoken in the audio intro: "Long Way Home"/);
  });

  it('sends an ASIN match with a different author to a person, and says the author is added', () => {
    const same = { asin: 'B06XWW14Y4', duration_seconds: 27130 };
    const cand = { asin: 'B06XWW14Y4', duration_sec: 27120 };
    expect(explainMatch(row(same, cand)).ready).toBe(true);
    const e = explainMatch(row(same, { ...cand, author: 'Someone Else' }));
    expect(e.ready).toBe(false);
    expect(e.action).toMatch(/adds Someone Else as an author/);
    expect(e.action).not.toMatch(/replaces/);
  });

  it('says what an apply does with each current author', () => {
    const others = [
      { id: 1, name: 'Stefan Rudnicki', drops: 'narrator' },
      { id: 2, name: 'Peter Purves', narrator: true },
    ];
    const r = row({ author: 'Stefan Rudnicki', other_authors: others }, { author: 'Orson Scott Card' });
    expect(explainMatch(r).action).toMatch(/replaces the author Stefan Rudnicki \(the narrator\) with Orson Scott Card/);
    expect(explainMatch(r).action).not.toMatch(/Purves|adds/);
    expect(explainMatch(r, [2]).action).toMatch(/Rudnicki \(the narrator\), Peter Purves with/);
    expect(replaceableAuthors(r).map((a) => a.id)).toEqual([2]);
    expect(replaceableAuthors(row({ other_authors: others }, { author: '' }))).toEqual([]);
  });

  it('does not take an unread author for a missing one', () => {
    const e = explainMatch(
      row({ author: '', author_unread: true, asin: 'B1', duration_seconds: 27130 }, { asin: 'B1', duration_sec: 27120 })
    );
    expect(e.ready).toBe(false);
    expect(e.action).not.toMatch(/fills/);
  });

  it('does not say an apply fills fields the row does not carry', () => {
    const e = explainMatch(row({}, { year: 2010, publisher: 'P' }));
    expect(e.action).not.toMatch(/year|publisher/);
  });
});
