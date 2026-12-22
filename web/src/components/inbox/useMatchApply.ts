// file: web/src/components/inbox/useMatchApply.ts
// guid: 217f106f-ca7b-42fb-82a6-f71b91c43d0d
//
// Applying one reviewed match, as the desktop Metadata lane's row Apply does: a
// single-book request with a 'row' pin of the candidate on screen, so the server
// refuses it if the match changed. The apply runs as a background job; the
// caller's list moves on at once and the outcome is reported when it lands.

import { useCallback, useEffect, useRef, useState } from 'react';
import {
  batchApplyFromCache,
  getBookOutcomes,
  markNoMatch,
  pollOperationV2,
  undoLastApply,
  type CandidateResult,
} from '../../services/api';
import { pinOfCandidate } from '../../lib/candidatePin';
import { refusalText } from '../../mobile/applyQueue';
import { errorText } from '../../mobile/useLoad';

export interface MatchResult {
  id: string;
  title: string;
  state: 'running' | 'applied' | 'refused' | 'changed' | 'unknown' | 'error' | 'undone';
  text?: string;
}

export interface MatchApply {
  /** Books the reviewer passed over or marked "no match" this visit. */
  skipped: string[];
  /** Books applied this visit, so a list can refill past them. */
  applying: string[];
  results: MatchResult[];
  note?: string;
  clearNote: () => void;
  busy: boolean;
  /** `dropAuthors`: current authors to replace with the match's. */
  apply: (r: CandidateResult, dropAuthors?: number[]) => Promise<void>;
  skip: (id: string) => void;
  noMatch: (id: string) => Promise<void>;
  undo: (id: string) => Promise<void>;
}

/** `onSettled` runs after a book's state changed on the server (applied, refused, no match, undone). */
export function useMatchApply(onSettled?: () => void): MatchApply {
  const [skipped, setSkipped] = useState<string[]>([]);
  const [applying, setApplying] = useState<string[]>([]);
  const [results, setResults] = useState<MatchResult[]>([]);
  const [note, setNote] = useState<string>();
  const [busy, setBusy] = useState(false);
  const alive = useRef(new AbortController());
  const settled = useRef(onSettled);
  useEffect(() => {
    settled.current = onSettled;
  });
  useEffect(() => {
    const ctrl = new AbortController();
    alive.current = ctrl;
    return () => ctrl.abort();
  }, []);

  const setResult = (id: string, patch: Partial<MatchResult>) =>
    setResults((rs) => rs.map((r) => (r.id === id ? { ...r, ...patch } : r)));

  const follow = async (id: string, opId: string, since: string) => {
    const signal = alive.current.signal;
    try {
      const op = await pollOperationV2(opId, undefined, 1500, { signal });
      const outcomes = await getBookOutcomes(id, 'candidate_apply');
      if (signal.aborted) return;
      const o = outcomes.latest.candidate_apply;
      if (o && o.at >= since) {
        if (o.result === 'ok') {
          setResult(id, { state: 'applied' });
        } else if (o.reason === 'candidate_stale') {
          // The match was refetched while it was on screen. Put the book back so
          // the new match is the one that gets reviewed.
          setApplying((a) => a.filter((x) => x !== id));
          setResult(id, { state: 'changed', text: 'This changed since you opened it. Check again.' });
        } else {
          setResult(id, { state: 'refused', text: refusalText(o) });
        }
      } else if (op.status !== 'completed') {
        setResult(id, { state: 'error', text: op.error_message || `job ${op.status}` });
      } else {
        setResult(id, { state: 'unknown', text: 'finished with no change recorded' });
      }
      settled.current?.();
    } catch (e) {
      if (!signal.aborted) setResult(id, { state: 'error', text: errorText(e) });
    }
  };

  const apply = async (r: CandidateResult, dropAuthors: number[] = []) => {
    if (!r.candidate || !r.candidate_hash) return;
    const id = r.book.id;
    setBusy(true);
    setNote(undefined);
    const since = new Date(Date.now() - 5000).toISOString();
    try {
      const pin = pinOfCandidate(r.candidate, r.candidate_hash, 'row');
      if (dropAuthors.length) pin.drop_author_ids = dropAuthors;
      const d = await batchApplyFromCache([id], undefined, { [id]: pin });
      const title = r.candidate.title || r.book.title;
      setApplying((a) => (a.includes(id) ? a : [...a, id]));
      setResults((rs) =>
        [{ id, title, state: 'running' as const }, ...rs.filter((x) => x.id !== id)].slice(0, 20)
      );
      void follow(id, d.op_id, since);
    } catch (e) {
      setNote(errorText(e));
    } finally {
      setBusy(false);
    }
  };

  const skip = useCallback((id: string) => setSkipped((s) => [...s, id]), []);

  const noMatch = async (id: string) => {
    setBusy(true);
    setNote(undefined);
    try {
      await markNoMatch(id);
      skip(id);
      settled.current?.();
    } catch (e) {
      setNote(errorText(e));
    } finally {
      setBusy(false);
    }
  };

  const undo = async (id: string) => {
    try {
      await undoLastApply(id);
      setResult(id, { state: 'undone', text: undefined });
      settled.current?.();
    } catch (e) {
      setResult(id, { state: 'error', text: `undo failed: ${errorText(e)}` });
    }
  };

  const clearNote = useCallback(() => setNote(undefined), []);
  return { skipped, applying, results, note, clearNote, busy, apply, skip, noMatch, undo };
}
