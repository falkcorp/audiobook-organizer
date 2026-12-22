// file: web/src/components/review/evidence/pairReason.ts
// guid: 3b7e1d5a-9c42-4f08-a6e1-5d2c8b0f7a93

import type { DedupCandidate } from '../../../services/api';
import { formatDuration } from '../../../utils/mediaFormat';
import { exactRuleLabel } from './signalLabels';
import { metadataQuality } from '../lanes/keepDecision';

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

/** A pair explained in words: why it is in the queue, and what to do. */
export interface PairExplanation {
  /** Facts, each a sentence, most important first. */
  why: string[];
  /** What the reviewer can do with it and why, in one or two sentences. */
  action: string;
  /** True when the evidence argues against these being one book. */
  doubtful: boolean;
}

function sameText(a?: string | null, b?: string | null): boolean {
  const x = (a ?? '').trim().toUpperCase().replace(/-/g, '');
  const y = (b ?? '').trim().toUpperCase().replace(/-/g, '');
  return x !== '' && x === y;
}

function sharedIds(c: DedupCandidate): string[] {
  const a = c.book_a;
  const b = c.book_b;
  if (!a || !b) return [];
  const out: string[] = [];
  if (sameText(a.asin, b.asin)) out.push(`ASIN ${a.asin}`);
  if (sameText(a.isbn13, b.isbn13)) out.push(`ISBN ${a.isbn13}`);
  else if (sameText(a.isbn, b.isbn)) out.push(`ISBN ${a.isbn}`);
  return out;
}

function ruleSentence(rule: string, c: DedupCandidate): string {
  switch (rule) {
    case 'file_hash':
      return 'Both books contain a byte-identical file (same content hash).';
    case 'isbn_asin': {
      const ids = sharedIds(c);
      return ids.length > 0
        ? `Both carry the same ${ids.join(' and ')}.`
        : 'Both carried the same ISBN or ASIN when the pair was found.';
    }
    case 'metadata_hash':
      return 'Both were matched to the same metadata source record.';
    case 'title_author':
      return 'Same author and same title. This rule reads only the names, not the audio.';
    case 'duration_title':
      return 'Their runtimes agree within 2% and their titles are close.';
    case 'organize_collision':
      return 'Organizing would put both at the same destination path.';
    default:
      return `Matched by the "${exactRuleLabel(rule)}" rule.`;
  }
}

function layerSentence(c: DedupCandidate): string {
  switch (c.layer as string) {
    case 'acoustid':
      return 'Their audio fingerprints match.';
    case 'book_signature':
      return 'Their whole-book audio signatures match.';
    case 'embedding':
      return 'Their titles, authors and descriptions read as very similar (text similarity, not audio).';
    case 'metadata_hash_match':
      return 'Both were matched to the same metadata source record.';
    case 'llm':
      return c.llm_reason
        ? `AI review: ${c.llm_reason}`
        : 'An AI review judged them likely the same book.';
    case 'manual':
      return 'This pair was queued by hand for review.';
    default:
      return `Found by the ${c.layer} check.`;
  }
}

/** k (2..4) when the longer runtime is k times the shorter within 2%, else 0. */
function runtimeMultiple(lo: number, hi: number): number {
  for (let k = 2; k <= 4; k++) {
    if (Math.abs(k * lo - hi) / hi <= 0.02) return k;
  }
  return 0;
}

/**
 * Explain a duplicate pair from the evidence the queue already carries: the
 * rule(s) recorded on the row, both runtimes, file hashes, paths and formats,
 * and the metadata-completeness comparison the keep recommendation uses.
 * Every sentence states what was compared and what it showed, so a reviewer
 * sees the logic and not just a number (owner, 2026-12-20).
 */
export function explainPair(c: DedupCandidate): PairExplanation {
  const a = c.book_a ?? undefined;
  const b = c.book_b ?? undefined;
  const why: string[] = [];
  let doubtful = false;
  let countedTwice: 'A' | 'B' | null = null;
  let multiple = 0;

  // The server sums each side's file rows; the lengths below are the stored
  // ones, which can hide a row holding many books.
  if (c.keep?.different_books) doubtful = true;

  const rules = (c.score_breakdown?.signals ?? [])
    .filter((s) => s.kind === 'exact_rule' && s.rule)
    .map((s) => s.rule as string);
  if (c.layer === 'exact') {
    if (rules.length === 0)
      why.push('An exact rule matched them, but the row does not record which one.');
    for (const r of [...new Set(rules)]) why.push(ruleSentence(r, c));
  } else {
    why.push(layerSentence(c));
  }

  const da = a?.duration ?? 0;
  const db = b?.duration ?? 0;
  if (da > 0 && db > 0) {
    const lo = Math.min(da, db);
    const hi = Math.max(da, db);
    const longer: 'A' | 'B' = da >= db ? 'A' : 'B';
    const shorter: 'A' | 'B' = longer === 'A' ? 'B' : 'A';
    const gap = (hi - lo) / hi;
    multiple = gap > 0.1 ? runtimeMultiple(lo, hi) : 0;
    if (gap <= 0.02) {
      why.push(`Both run ${formatDuration(lo)}, so the audio length agrees.`);
    } else if (multiple > 0) {
      countedTwice = longer;
      why.push(
        `${longer} runs ${formatDuration(hi)}, exactly ${multiple}x ${shorter}'s ${formatDuration(lo)}. ` +
          `That is the shape of one book whose files count the same audio ${multiple} times (for example ${multiple} copies of one file in its folder), not a different recording.`
      );
    } else if (gap <= 0.2) {
      why.push(
        `Lengths differ by ${Math.round(gap * 100)}% (${formatDuration(da)} vs ${formatDuration(db)}): close, but could be abridged vs unabridged or a different edition.`
      );
    } else {
      doubtful = true;
      why.push(
        `Lengths differ by ${Math.round(gap * 100)}% (${formatDuration(da)} vs ${formatDuration(db)}), which points to different recordings.`
      );
    }
  } else {
    const unknown = [da > 0 ? null : 'A', db > 0 ? null : 'B'].filter(Boolean).join(' and ');
    why.push(`${unknown}'s length is unknown, so the audio length could not be compared.`);
  }

  const hashesA = [a?.file_hash, a?.original_file_hash, a?.organized_file_hash].filter(Boolean);
  const hashesB = new Set(
    [b?.file_hash, b?.original_file_hash, b?.organized_file_hash].filter(Boolean)
  );
  const sameFile = hashesA.some((h) => hashesB.has(h));
  if (sameFile && !rules.includes('file_hash')) {
    why.push('Their main files are byte-identical (same content hash).');
  }
  const samePath = !!a?.file_path && a.file_path === b?.file_path;
  if (samePath) why.push('Both rows point at the same file on disk.');
  if (a?.format && b?.format && a.format.toLowerCase() !== b.format.toLowerCase()) {
    why.push(`A is ${a.format}, B is ${b.format}.`);
  }

  const qA = metadataQuality(a);
  const qB = metadataQuality(b);
  const better: 'A' | 'B' | null = qA > qB ? 'A' : qB > qA ? 'B' : null;
  const has = (x: typeof a, y: typeof a) => {
    const out: string[] = [];
    if (x?.asin && !y?.asin) out.push('an ASIN');
    if ((x?.isbn13 || x?.isbn) && !(y?.isbn13 || y?.isbn)) out.push('an ISBN');
    if (x?.cover_url && !y?.cover_url) out.push('a cover');
    if (x?.narrator && !y?.narrator) out.push('a narrator');
    if (x?.description && !y?.description) out.push('a description');
    if (x?.publisher && !y?.publisher) out.push('a publisher');
    return out;
  };

  let action: string;
  if (samePath) {
    action = 'Two database rows for one file: merging removes the extra row and no audio is lost.';
  } else if (doubtful) {
    action =
      'Check before merging: the files say these are likely different books or recordings. Use "Not dupes" if they are different editions you want to keep.';
  } else {
    // The card shows the server's pick and its reason on its own line. A second
    // pick from metadata alone could name the other copy.
    const keepNote = c.keep
      ? ''
      : better
        ? `Suggested keep: ${better}, because it has ${has(better === 'A' ? a : b, better === 'A' ? b : a).join(', ') || 'more complete metadata'} that the other lacks.`
        : 'Neither side has more complete metadata, so pick by format or file quality.';
    const twiceNote = countedTwice
      ? ` ${countedTwice}'s ${multiple}x length is a counting problem, not extra content; it is not a reason to keep or drop ${countedTwice}.`
      : '';
    action = (keepNote + twiceNote).trim();
  }
  return { why, action, doubtful };
}
