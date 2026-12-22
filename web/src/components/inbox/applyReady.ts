// file: web/src/components/inbox/applyReady.ts
// guid: 3b5a8a79-c5fd-4d59-a886-4663cdefd6c3
//
// Which matches "Apply all ready" sends: the queue's own Metadata list, best
// first, kept only where every check the card shows agrees (explainMatch.ready).

import {
  getReviewPage,
  type CandidatePin,
  type CandidateResult,
  type ReviewPageResponse,
} from '../../services/api';
import { pinOfCandidate } from '../../lib/candidatePin';
import { explainMatch, isApplicable } from '../../mobile/applyQueue';

/** Most books one "Apply all ready" sends: one request, one job, one undoable step. */
export const APPLY_READY_MAX = 500;

const PAGE = 500;

export interface ReadyMatches {
  rows: CandidateResult[];
  pins: Record<string, CandidatePin>;
  /** Matches looked at to find them, out of the whole list. */
  checked: number;
  total: number;
}

export async function collectReady(
  exclude: ReadonlySet<string>,
  signal: AbortSignal,
  onProgress?: (checked: number, total: number) => void
): Promise<ReadyMatches> {
  const rows: CandidateResult[] = [];
  const pins: Record<string, CandidatePin> = {};
  let checked = 0;
  let total: number;
  let max = APPLY_READY_MAX;
  for (;;) {
    const page: ReviewPageResponse = await getReviewPage(
      { preset: 'actionable', limit: PAGE, offset: checked },
      signal
    );
    total = page.total_count;
    if (page.bulk_apply_max_items && page.bulk_apply_max_items > 0) {
      max = Math.min(max, page.bulk_apply_max_items);
    }
    for (const r of page.results) {
      if (rows.length >= max) break;
      checked += 1;
      const id = r.book.id;
      if (exclude.has(id) || pins[id] || !isApplicable(r) || !explainMatch(r).ready) continue;
      pins[id] = pinOfCandidate(r.candidate!, r.candidate_hash!, 'review_bulk');
      rows.push(r);
    }
    onProgress?.(checked, total);
    if (rows.length >= max || page.results.length === 0 || checked >= total) break;
  }
  return { rows, pins, checked, total };
}
