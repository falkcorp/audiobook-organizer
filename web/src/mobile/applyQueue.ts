// file: web/src/mobile/applyQueue.ts
// guid: 426299be-4898-4021-9f47-31adfef187cb
//
// Pure helpers for the phone Apply screen: the review query it asks for, the
// current-vs-candidate comparison rows, and plain words for an apply refusal.

import type { BookOutcomeRow, CandidateResult, OtherAuthor, ReviewPageParams } from '../services/api';
import { formatDuration } from '../utils/mediaFormat';
import { APPLY_DEFAULTS, type ApplyFilters } from './filters';

/**
 * The queue's review query: matched books only, decided books left out, and
 * the filters from the screen's panel. Its defaults keep only whole-book
 * matches, best first: hide_runtime drops a candidate whose runtime disagrees
 * with the book's (a chapter file or a fragment matched to a whole book),
 * hide_multi_book drops folders that hold several books. The server's apply
 * gate still checks every apply; this keeps rows it would refuse off the
 * screen unless the reviewer turns those switches off. `skipped` and
 * `applying` are this session's books, echoed so a reload refills the queue
 * past them.
 */
export function applyQueueParams(
  skipped: string[],
  applying: string[],
  limit: number,
  f: ApplyFilters = APPLY_DEFAULTS
): ReviewPageParams {
  return {
    hide_applied: true,
    hide_rejected: true,
    hide_skipped: true,
    hide_no_match: true,
    hide_runtime: f.hideRuntime,
    hide_multi_book: f.hideMultiBook,
    match_language: f.matchLanguage || undefined,
    has_transcription: f.hasTranscription || undefined,
    transcription_matched: f.transcriptionMatched || undefined,
    transcription_runtime_flagged: f.transcriptionRuntimeFlagged || undefined,
    q: f.q.trim() || undefined,
    source: f.source || undefined,
    min_confidence: f.minScore > 0 ? f.minScore : undefined,
    skipped,
    applying,
    sort: f.sort,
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

/** compareRows lines up the book's current values against the candidate's. */
export function compareRows(r: CandidateResult): CompareRow[] {
  const b = r.book;
  const c = r.candidate;
  if (!c) return [];
  const rows: Array<[string, string, string]> = [
    ['Title', b.title ?? '', c.subtitle ? `${c.title}: ${c.subtitle}` : c.title],
    ['Author', b.author ?? '', c.author ?? ''],
    ['Narrator', b.narrator ?? '', c.narrator ?? ''],
    // The series name and the book's number in it are two fields, compared
    // apart: a candidate that only fixes the number must not read as a new series.
    ['Series', b.series ?? '', c.series ?? ''],
    ['Book #', b.series_position ?? '', c.series_position ?? ''],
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
  language_mismatch: 'the match is in another language',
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

/** Current authors the reviewer can choose to replace: an apply keeps them otherwise. */
export function replaceableAuthors(r: CandidateResult): OtherAuthor[] {
  return r.candidate?.author ? (r.book.other_authors ?? []).filter((a) => !a.drops) : [];
}

const DROPPED: Record<NonNullable<OtherAuthor['drops']>, string> = {
  narrator: 'the narrator',
  title: "the book's title, series or folder name",
  not_a_name: 'not an author name',
};

/** A metadata match explained in words: why this match, and why it is safe to apply. */
export interface MatchExplanation {
  why: string[];
  action: string;
  /** True when something in the evidence argues against applying. */
  caution: boolean;
  /**
   * True when the checks agree it is the same book: a complete runtime, and
   * either the ASIN or both title and author, with no author that disagrees.
   * "Apply all ready" sends only these.
   */
  ready: boolean;
}

const loose = (s?: string) =>
  (s ?? '')
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, ' ')
    .trim();

const SEARCH_SOURCE: Record<string, string> = {
  transcribed_title: 'the title spoken in the audio intro',
  title: "the book's title",
  folder_title: "the book's folder name",
  folder_volume: "the book's folder name and number",
  file_stem: "the file's name",
  series_volume: "the book's series, for its number and length (the title differs)",
};

/**
 * Explain a metadata match from the evidence the review row carries: how it
 * was found, which identity fields agree (ASIN, title, author, narrator,
 * runtime), what the score was built from, and what applying would change.
 * Owner, 2026-12-20: show the logic applied, not just the numbers.
 *
 * `dropAuthors` are the current authors the reviewer chose to replace.
 */
export function explainMatch(r: CandidateResult, dropAuthors: readonly number[] = []): MatchExplanation {
  const b = r.book;
  const c = r.candidate;
  if (!c) return { why: [], action: '', caution: false, ready: false };
  const why: string[] = [];
  let caution = false;
  let sameId = false;
  let titleOk = false;
  let authorOk = false;
  let authorDiffers = false;
  let runtimeOk = false;

  if (c.search_query_source) {
    const src = SEARCH_SOURCE[c.search_query_source] ?? c.search_query_source;
    why.push(`Found on ${c.source}${c.from_catalog ? ' (local catalog)' : ''} by searching ${src}${c.search_query ? `: "${c.search_query}"` : ''}.`);
  } else {
    why.push(`Found on ${c.source}${c.from_catalog ? ' (local catalog)' : ''}.`);
  }

  if (b.asin && c.asin) {
    sameId = loose(b.asin) === loose(c.asin);
    if (sameId) why.push(`Same ASIN the book already carries (${c.asin}): this is the same product.`);
    else {
      caution = true;
      why.push(`The book already has ASIN ${b.asin}, but this match is ${c.asin}.`);
    }
  }

  const ct = loose(c.title);
  const bt = loose(b.title);
  if (ct && bt) {
    titleOk = ct === bt || ct.includes(bt) || bt.includes(ct);
    if (ct === bt) why.push('Title matches exactly.');
    else if (titleOk) why.push(`Title matches apart from extra words ("${b.title}" vs "${c.title}").`);
    else why.push(`Title differs: the book says "${b.title}", the match says "${c.title}".`);
  }
  if (b.author_unread) {
    caution = true;
    why.push("The book's current author could not be read, so it could not be compared.");
  } else if (b.author && c.author) {
    authorOk = loose(b.author) === loose(c.author);
    authorDiffers = !authorOk;
    why.push(authorOk ? 'Author matches.' : `Author differs: "${b.author}" vs "${c.author}".`);
  }
  if (b.narrator && c.narrator) {
    why.push(loose(b.narrator) === loose(c.narrator) ? 'Narrator matches.' : `Narrator differs: "${b.narrator}" vs "${c.narrator}".`);
  }

  const bd = b.duration_seconds ?? 0;
  const cd = c.duration_sec ?? 0;
  if (bd > 0 && cd > 0) {
    const diff = Math.abs(bd - cd);
    const pct = Math.round((diff / Math.max(bd, cd)) * 100);
    if (diff <= 600) {
      runtimeOk = true;
      why.push(`Runtimes agree: the book runs ${formatDuration(bd)}, the match ${formatDuration(cd)}.`);
    } else {
      caution = true;
      const k = Math.max(bd, cd) / Math.min(bd, cd);
      const mult = [2, 3, 4].find((n) => Math.abs(k - n) / n <= 0.02);
      why.push(
        `Runtimes differ by ${pct}%: the book runs ${formatDuration(bd)}, the match ${formatDuration(cd)}` +
          (mult && bd > cd
            ? `. The book is exactly ${mult}x the match, which usually means its files count the same audio ${mult} times, not a different book.`
            : bd < cd
              ? '. The book may be only part of this title.'
              : '.')
      );
    }
  } else if (b.runtime_status === 'partial') {
    why.push("Only part of the book's length is known, so the runtime could not confirm the match.");
  } else {
    why.push('One side has no runtime, so length could not confirm the match.');
  }
  if (c.transcript_disagrees) {
    caution = true;
    why.push('The audio intro names a different book than the title, so the search may have looked up the wrong book.');
  }
  if (c.transcription_runtime_check?.detail) why.push(c.transcription_runtime_check.detail);
  if (c.apply_check?.identity_stale) {
    caution = true;
    why.push('This match was found for an ASIN the book no longer carries.');
  }

  const steps = c.score_breakdown?.steps ?? [];
  if (steps.length > 0) {
    const parts = steps
      .filter((s) => s.op !== 'base')
      .slice(0, 4)
      .map((s) => `${s.label} (${s.op === 'multiply' ? `x${s.operand.toFixed(2)}` : s.op === 'add' ? `${s.operand >= 0 ? '+' : ''}${Math.round(s.operand)}` : 'replaced'})`);
    why.push(`Score ${Math.round(c.score * 100)}${parts.length ? `: ${parts.join(', ')}` : ''}.`);
  }

  // Year and publisher are not on the row, so an empty "current" there means
  // "not known here", not "empty on the book". An apply keeps a real author and
  // adds the match's beside them, unless the reviewer replaces them; it drops a
  // credit that is only the narrator or a title by itself.
  const rows = compareRows(r).filter(
    (x) => x.label !== 'Year' && x.label !== 'Publisher' && !(x.label === 'Author' && (b.author_unread || authorDiffers))
  );
  const filled = rows.filter((x) => x.changed && !x.current).map((x) => x.label.toLowerCase());
  const replaced = rows.filter((x) => x.changed && x.current && x.label !== 'Length').map((x) => x.label.toLowerCase());
  const changes: string[] = [];
  if (filled.length) changes.push(`fills ${filled.join(', ')}`);
  if (replaced.length) changes.push(`replaces ${replaced.join(', ')}`);
  const dropped = (b.other_authors ?? []).filter((a) => a.drops || dropAuthors.includes(a.id));
  if (c.author && dropped.length) {
    const names = dropped.map((a) => (a.drops ? `${a.name} (${DROPPED[a.drops]})` : a.name)).join(', ');
    changes.push(`replaces the author ${names} with ${c.author}`);
  } else if (authorDiffers) changes.push(`adds ${c.author} as an author`);
  const what = changes.length ? `Applying ${changes.join(' and ')}.` : 'Applying changes none of the fields shown here.';
  const agrees = runtimeOk && (sameId || (titleOk && authorOk));
  const action = caution
    ? `${what} Check the warnings above first; use "Other matches" if this is the wrong book.`
    : agrees
      ? `${what} ${sameId ? 'The ASIN' : 'Title and author'} and the runtime agree, so this is the same book; Undo is available after.`
      : `${what} Not every check could confirm it (see above), so compare the fields before applying.`;
  const ready =
    agrees && !caution && !authorDiffers && b.runtime_status !== 'partial' && !c.transcription_runtime_check;
  return { why, action, caution, ready };
}
