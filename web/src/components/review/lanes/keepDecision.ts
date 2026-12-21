// file: web/src/components/review/lanes/keepDecision.ts
// guid: 8f2a6d10-4b73-4c58-9e14-7a0c3b5d29e6
//
// Which side of a duplicate pair should survive a merge.
//
// This lived inside UnifiedDedupTab as a private function whose whole purpose
// was keeping two call sites honest: the recommended-keep chip in the render
// and the `m` keyboard shortcut. Its comment promised they "can never drift".
//
// The port splits those two call sites across a hook and a component, so the
// promise no longer holds by proximity and has to hold by construction. Hence a
// module of its own, imported by both. Re-deriving the decision in either place
// would reintroduce exactly the drift the original was written to prevent: a
// reviewer pressing `m` on the row whose ★ chip points at B, and keeping A.

import type { Book, DedupCandidate } from '../../../services/api';

/**
 * A rough completeness score for a book's metadata, used only to compare the
 * two sides of one pair. The absolute value is not meaningful and is not shown
 * to the reviewer -- only the comparison and the band it falls in are.
 *
 * Note this is not a field count. A title is worth nothing if it is a
 * placeholder, and the two placeholders actually present in this library --
 * the literal string "TITLE" and a bare ULID left over from an import that
 * never resolved -- score zero rather than two. Counting them would recommend
 * keeping the side with no real title at all.
 */
export function metadataQuality(book: Book | null | undefined): number {
  if (!book) return 0;
  let score = 0;
  const title = book.title ?? '';
  const isGarbageTitle =
    !title || title.toUpperCase() === 'TITLE' || /^[0-9A-Z]{26}$/.test(title.trim());
  if (!isGarbageTitle) score += 2;
  // An external id is the strongest signal: it is what makes the row
  // re-matchable later, so it outweighs a title.
  if (book.asin) score += 3;
  if (book.isbn13 || book.isbn) score += 2;
  if (book.cover_url) score += 1;
  if (book.narrator) score += 0.5;
  if (book.description) score += 0.5;
  if (book.publisher) score += 0.5;
  return score;
}

/** Quality bands for the chip. Thresholds are shared so the chip and any future caller agree. */
export type QualityBand = 'rich' | 'partial' | 'poor';

export function qualityBand(score: number): QualityBand {
  if (score >= 6) return 'rich';
  if (score >= 3) return 'partial';
  return 'poor';
}

export interface KeepRecommendation {
  keepId: string;
  label: 'A' | 'B';
}

/**
 * Which side to keep, or `null` when there is no pick.
 *
 * The pick is the server's (`candidate.keep`, keep_choice.go): the library's
 * one version rule, where an m4b with chapters beats an m4b without, which
 * beats every other format, and metadata only decides between copies of the
 * same kind. The owner asked on 2026-12-21 for Dupes to weigh chapters; the
 * metadata-only score above could not. The server applies the same choice to
 * every merge sent without a keep id, so the chip, `m` and "Merge selected"
 * all keep the same book.
 *
 * `null` means the server held the pair (the better copy is outside the
 * library, `keep.held`) or sent no pick (a book's files could not be read).
 * Either way the reviewer picks A or B; nothing here invents a side.
 */
export function recommendedKeepSide(candidate: DedupCandidate): KeepRecommendation | null {
  const k = candidate.keep;
  if (!k || k.held || !k.side) return null;
  return k.side === 'a'
    ? { keepId: candidate.entity_a_id, label: 'A' }
    : { keepId: candidate.entity_b_id, label: 'B' };
}

/** The sentence that says which book to keep and why, or '' when none was sent. */
export function keepWhy(candidate: DedupCandidate): string {
  return candidate.keep?.why ?? '';
}

/**
 * The id `m` merges on: the recommendation, or `null` when there is none (a
 * held pair, or no pick sent). `m` then refuses and says why rather than
 * defaulting to A, which used to keep a coin-flip side on every tie.
 */
export function keepIdForMerge(candidate: DedupCandidate): KeepRecommendation | null {
  return recommendedKeepSide(candidate);
}
