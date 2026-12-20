// file: web/src/mobile/applyQueue.ts
// guid: 426299be-4898-4021-9f47-31adfef187cb
//
// Pure helpers for the phone Apply screen: the review query it asks for, the
// current-vs-candidate comparison rows, and plain words for an apply refusal.

import type { BookOutcomeRow, CandidateResult, ReviewPageParams } from '../services/api';
import { formatDuration } from '../utils/mediaFormat';

/**
 * The queue's review query: matched books only, best match first, and only
 * whole-book matches. hide_runtime drops a candidate whose runtime disagrees
 * with the book's (a chapter file or a fragment matched to a whole book),
 * hide_multi_book drops folders that hold several books. The server's apply
 * gate still checks every apply; this keeps rows it would refuse off the
 * screen. `skipped` and `applying` are this session's books, echoed so a
 * reload refills the queue past them.
 */
export function applyQueueParams(skipped: string[], applying: string[], limit: number): ReviewPageParams {
  return {
    hide_applied: true,
    hide_rejected: true,
    hide_skipped: true,
    hide_no_match: true,
    hide_runtime: true,
    hide_multi_book: true,
    skipped,
    applying,
    sort: 'confidence',
    limit,
  };
}

/** A row the queue can show: a matched book with a candidate and its hash. */
export function isApplicable(r: CandidateResult): boolean {
  return r.status === 'matched' && !!r.candidate && !!r.candidate_hash && !r.owner_rejected;
}

export interface CompareRow {
  label: string;
  current: string;
  candidate: string;
  /** The candidate would change this field. */
  changed: boolean;
}

const norm = (s: string) => s.trim().toLowerCase();

function seriesText(name?: string, pos?: string): string {
  if (!name) return '';
  return pos ? `${name} #${pos}` : name;
}

/** compareRows lines up the book's current values against the candidate's. */
export function compareRows(r: CandidateResult): CompareRow[] {
  const b = r.book;
  const c = r.candidate;
  if (!c) return [];
  const rows: Array<[string, string, string]> = [
    ['Title', b.title ?? '', c.subtitle ? `${c.title}: ${c.subtitle}` : c.title],
    ['Author', b.author ?? '', c.author ?? ''],
    ['Narrator', b.narrator ?? '', c.narrator ?? ''],
    ['Series', seriesText(b.series, b.series_position), seriesText(c.series, c.series_position)],
    [
      'Length',
      b.duration_seconds ? formatDuration(b.duration_seconds) : '',
      c.duration_sec ? formatDuration(c.duration_sec) : '',
    ],
    ['ASIN', b.asin ?? '', c.asin ?? ''],
    ['Year', '', c.year ? String(c.year) : ''],
    ['Publisher', '', c.publisher ?? ''],
  ];
  return rows
    .filter(([, cur, cand]) => cur !== '' || cand !== '')
    .map(([label, current, candidate]) => ({
      label,
      current,
      candidate,
      changed: candidate !== '' && norm(candidate) !== norm(current),
    }));
}

const REASONS: Record<string, string> = {
  identity_stale: 'the book was retitled since this match was found; search again',
  transcription_mismatch: "the audio intro doesn't match this candidate",
  transcription_runtime_unverified: "the runtime didn't confirm the audio match",
  runtime_mismatch: "the candidate's length doesn't match the book (a fragment?)",
  runtime_unknown_on_overwrite: "the book's length is unknown, so it won't overwrite",
  partial_book: 'this is only part of a book',
  several_books: 'the files are several whole books; split the book first',
  review_only_source: 'this source needs a review on the desktop',
  score_below_floor: 'the match score is too low',
  title_disagrees: "the title doesn't agree",
  title_unconfirmed: "the title couldn't be confirmed",
  narrator_mismatch: "the narrator doesn't match",
  asin_conflict: 'the book already has a different ASIN',
  insufficient_evidence: 'not enough evidence it is the same book',
  sequence_mismatch: 'the series number differs',
  owner_rejected: 'you rejected this match or marked the book no match',
  candidate_stale: 'the match changed since the screen loaded; reload',
  book_retired: 'the book was merged or trashed',
  rename_blocked: 'the files could not be renamed',
  locked_fields: 'the fields are locked',
};

/** refusalText turns a candidate_apply outcome into one short line. */
export function refusalText(o: Pick<BookOutcomeRow, 'reason' | 'detail'>): string {
  const code = o.reason === 'gate_refused' && o.detail ? o.detail : (o.reason ?? '');
  return REASONS[code] ?? (o.detail || code || 'unknown reason').replace(/_/g, ' ');
}
