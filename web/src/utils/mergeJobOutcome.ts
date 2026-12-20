// file: web/src/utils/mergeJobOutcome.ts
// guid: 5e1b8c72-94d3-4a0f-b6e2-0c7d9f3a1b48

import {
  awaitMergeJob,
  linkDedupCandidate,
  type MergeJobEnd,
  type MergeJobStart,
} from '../services/api';

/** True when a merge route answered with a run to follow. */
export function isMergeJobStart(v: unknown): v is MergeJobStart {
  return !!v && typeof v === 'object' && typeof (v as MergeJobStart).operation_id === 'string';
}

export interface MergeJobToast {
  message: string;
  severity: 'success' | 'warning' | 'error';
}

const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

/**
 * The toast for a finished books.dedup.candidate-merge run: what merged, what
 * did not and why (the first reason), and the proof step's answer, whether
 * every merged-away book now reads as gone.
 */
export function describeMergeJob(end: MergeJobEnd): MergeJobToast {
  const r = end.result;
  if (!r) {
    if (end.status === 'completed') {
      return {
        message:
          'The merge finished, but its result could not be read. See Activity for what it did.',
        severity: 'warning',
      };
    }
    return {
      message: `The merge ${end.status === 'canceled' ? 'was cancelled' : 'failed'}${
        end.errorMessage ? `: ${end.errorMessage}` : ''
      }. Nothing it did not report was merged.`,
      severity: 'error',
    };
  }
  const parts: string[] = [];
  const unit = r.scope === 'cluster' ? 'book' : 'pair';
  parts.push(
    r.scope === 'cluster'
      ? `Merged ${plural(r.merged, 'book')} into one`
      : `Merged ${r.merged} of ${plural(r.requested, unit)}`
  );
  if (r.already_merged > 0) parts.push(`${r.already_merged} already merged`);
  if (r.refused > 0) parts.push(`${r.refused} refused`);
  if (r.failed > 0) parts.push(`${r.failed} failed`);
  let message = parts.join(', ');
  const reason = r.failures?.find((f) => f.reason)?.reason;
  if (reason && (r.refused > 0 || r.failed > 0)) message += ` (${reason})`;
  const v = r.verify;
  const stillLive = v?.still_live?.length ?? 0;
  if (v && v.checked > 0) {
    message +=
      stillLive > 0
        ? `. Checked the merged-away books: ${stillLive} of ${v.checked} still show as live books.`
        : (v.checked === 1
            ? '. Checked: the merged-away book is gone'
            : `. Checked: all ${v.checked} merged-away books are gone`) +
          (v.stale_pairs_closed > 0
            ? `, ${plural(v.stale_pairs_closed, 'leftover pair')} closed.`
            : '.');
  } else {
    message += '.';
  }
  if (v?.error) message += ` The check hit an error: ${v.error}.`;
  const bad = r.failed > 0 || stillLive > 0 || !!v?.error;
  const partial = r.refused > 0 || end.status !== 'completed';
  return {
    message,
    severity:
      r.merged === 0 && r.already_merged === 0 ? 'error' : bad || partial ? 'warning' : 'success',
  };
}

/**
 * Merges one pair and waits for its run, for the screens that show one pair at
 * a time (the compare drawer, the phone page). It throws the run's own words
 * when nothing merged, and returns the toast to show otherwise.
 */
export async function mergePairAndWait(
  candidateId: number,
  keepId?: string
): Promise<MergeJobToast> {
  const start = await linkDedupCandidate(candidateId, keepId);
  if (!start) return { message: 'Merged', severity: 'success' };
  const plan = describeMergeJob(await awaitMergeJob(start.operation_id));
  if (plan.severity === 'error') throw new Error(plan.message);
  return plan;
}
