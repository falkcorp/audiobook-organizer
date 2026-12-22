// file: web/src/components/inbox/needs.ts
// guid: 03732d57-b574-4101-8842-01828dbdaeae
//
// Why each kind of card needs the owner: what stopped it from being settled
// automatically. NeedsYou shows it at the top of the card.

import type { CandidateResult, DedupCandidate, ReviewItem } from '../../services/api';
import { defaultActionFor, labelForAction, parsePayload } from '../../lib/reviewPayload';
import { explainMatch } from '../../mobile/applyQueue';
import { explainPair } from '../review/evidence/pairReason';

export interface Needs {
  text: string;
  /** Something argues against just saying yes. */
  warn: boolean;
}

/** Why a match is waiting for the owner instead of having been applied. */
export function matchNeedsYou(row: CandidateResult): Needs {
  if (row.book.all_files_missing) {
    return {
      warn: true,
      text: "None of this book's files are on disk. A match only fixes the details; it does not bring the audio back.",
    };
  }
  const { caution, ready } = explainMatch(row);
  if (caution) {
    return {
      warn: true,
      text: 'A match was found, but one of the checks argues against it, so it was not applied automatically. You decide.',
    };
  }
  if (ready) {
    return {
      warn: false,
      text: 'This match looks right, and it is only written to the book once you approve it.',
    };
  }
  return {
    warn: false,
    text: 'A match was found, but the checks could not confirm it is the same book. Compare the two before applying.',
  };
}

/** Why a pair is waiting for the owner instead of having been merged. */
export function pairNeedsYou(c: DedupCandidate): Needs {
  if (explainPair(c).doubtful) {
    return {
      warn: true,
      text: 'These two were paired up, but some of the evidence says they are different books, so nothing was merged. You decide.',
    };
  }
  if (c.keep?.held) {
    return {
      warn: true,
      text: 'These look like the same book, but neither copy is clearly the better one to keep. Pick one.',
    };
  }
  return {
    warn: false,
    text: 'These look like the same book twice. Linking them has no one-tap undo, so it waits for you.',
  };
}

/** Why a held group is waiting for the owner. */
export function groupNeedsYou(item: ReviewItem): Needs {
  if (item.status === 'needs_attention') {
    const what = labelForAction(item.apply_abandoned_action);
    return {
      warn: true,
      text: `${what ? `"${what}"` : 'An approved change'} was interrupted part-way and given up on, so it may be half done. Check the files, then approve again to finish it or reject it.`,
    };
  }
  const payload = parsePayload(item.payload);
  const recommended = defaultActionFor(payload);
  return recommended
    ? {
        warn: false,
        text: `The scan suggests "${labelForAction(recommended)}", but it does not change which files make up a book without your OK.`,
      }
    : {
        warn: true,
        text: 'The scan could not tell what these files are, so it left them alone. Pick what to do with them.',
      };
}
