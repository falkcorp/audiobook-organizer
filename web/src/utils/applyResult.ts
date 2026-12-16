// file: web/src/utils/applyResult.ts
// guid: 1aa68a4c-6d29-4e9f-9e10-15a6ce0e1f71

/**
 * What one finished "Apply Cached Metadata" run did, read from its final
 * progress message: "complete: applied N of M (reason count, reason count, ...)".
 */
export interface ApplyResult {
  applied: number;
  total: number;
  /** Every non-zero count in the summary, in the server's order. */
  reasons: { label: string; count: number }[];
}

/** The HEAD def id of the bulk apply; the native kind is books.<this>. */
export const BATCH_APPLY_DEF_ID = 'metadata.batch-apply-cached';

/** True for a run of the bulk apply, by def id or native kind. */
export function isBatchApplyRun(op: { def_id?: string; kind?: string }): boolean {
  return op.def_id === BATCH_APPLY_DEF_ID || op.kind === `books.${BATCH_APPLY_DEF_ID}`;
}

const HEAD_RE = /applied (\d+) of (\d+)/;
const PAIR_RE = /^(.*?)\s+(\d+)(?:\s+books)?$/;

/** Parses the run's final message; null when it is not an apply summary. */
export function parseApplyResult(message: string | null | undefined): ApplyResult | null {
  if (!message) return null;
  const head = HEAD_RE.exec(message);
  if (!head) return null;
  const reasons: { label: string; count: number }[] = [];
  const open = message.indexOf('(', head.index);
  const close = open >= 0 ? message.indexOf(')', open) : -1;
  if (open >= 0 && close > open) {
    for (const part of message.slice(open + 1, close).split(',')) {
      const m = PAIR_RE.exec(part.trim());
      if (!m) continue;
      const count = Number(m[2]);
      if (count > 0) reasons.push({ label: m[1], count });
    }
  }
  return { applied: Number(head[1]), total: Number(head[2]), reasons };
}

/** One line for a toast or the bell: "Applied 0 of 99 — reviewed candidate changed since it was shown 90, ...". */
export function describeApplyResult(r: ApplyResult): string {
  const head = `Applied ${r.applied.toLocaleString()} of ${r.total.toLocaleString()}`;
  if (r.reasons.length === 0) return head;
  return `${head} — ${r.reasons.map((x) => `${x.label}: ${x.count.toLocaleString()}`).join('; ')}`;
}
