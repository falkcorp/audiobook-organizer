// file: web/src/components/review/evidence/pairReason.ts
// guid: 3b7e1d5a-9c42-4f08-a6e1-5d2c8b0f7a93

import type { DedupCandidate } from '../../../services/api';
import { formatDuration } from '../../../utils/mediaFormat';
import { exactRuleLabel } from './signalLabels';

/**
 * What put the pair in the queue, in words. "exact" is the collector's bucket,
 * not a claim that the audio matches: it covers identical file content, a
 * shared ISBN/ASIN, a shared metadata record and plain "same author and
 * title". Its similarity is always 1.0 and is not a score, so no percentage
 * is shown for it (2026-12-20: "The Long Way Home" read as "exact 100%"
 * between a 15h and a 7h 32m book, matched on title alone).
 */
export function pairReason(c: DedupCandidate): string {
  if (c.layer !== 'exact') return c.layer;
  const rule = c.score_breakdown?.signals?.find((s) => s.kind === 'exact_rule')?.rule;
  return rule ? exactRuleLabel(rule) : 'Exact match (rule not recorded)';
}

/**
 * A warning when the two runtimes are more than 10% apart, or null. A whole
 * multiple (2x, 3x within 2%) is named as such: that shape is one book whose
 * files count the same audio more than once, not a different recording.
 */
export function runtimeGapNote(a?: number | null, b?: number | null): string | null {
  if (!a || !b || a <= 0 || b <= 0) return null;
  const lo = Math.min(a, b);
  const hi = Math.max(a, b);
  if ((hi - lo) / hi <= 0.1) return null;
  const head = `Runtimes differ: ${formatDuration(a)} vs ${formatDuration(b)}`;
  for (let k = 2; k <= 4; k++) {
    if (Math.abs(k * lo - hi) / hi <= 0.02) {
      return `${head}. One is ${k}x the other, so one book probably counts the same audio ${k} times; check before keeping it.`;
    }
  }
  return `${head}. These may be different recordings.`;
}
