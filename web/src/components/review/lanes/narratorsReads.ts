// file: web/src/components/review/lanes/narratorsReads.ts
// guid: b472b74f-2fbc-4334-9a26-b1a8d05146b8
//
// The Narrators sub-view's reads and its one write (narrator_dupes.go on the
// server). Same shape as authorsReads.ts: apiFetch with a signal and a deadline.

import { apiFetch } from '../../../utils/apiFetch';

const API_BASE = '/api/v1';
const READ_TIMEOUT_MS = 60_000;

export interface NarratorRef {
  id: number;
  name: string;
  book_count: number;
}

export interface NarratorGroup {
  canonical: NarratorRef;
  variants: NarratorRef[];
  book_count: number;
  /** Same letters in every name; false = paired by the looser matcher. */
  exact?: boolean;
}

export interface NarratorGroupsResponse {
  groups: NarratorGroup[];
  totalNarrators: number;
}

async function failure(response: Response, fallback: string): Promise<Error> {
  const body = await response.json().catch(() => ({}));
  const message =
    typeof (body as { error?: unknown }).error === 'string'
      ? (body as { error: string }).error
      : '';
  return new Error(message || `${fallback} (HTTP ${response.status})`);
}

/** GET /narrators/duplicates (refresh recomputes instead of answering from the cache). */
export async function fetchNarratorGroups(
  signal: AbortSignal,
  refresh = false
): Promise<NarratorGroupsResponse> {
  const response = await apiFetch(
    `${API_BASE}/narrators/duplicates${refresh ? '?refresh=1' : ''}`,
    {
      signal,
      timeoutMs: READ_TIMEOUT_MS,
    }
  );
  if (!response.ok) throw await failure(response, 'Failed to fetch duplicate narrators');
  const body = await response.json();
  const data = body.data ?? body ?? {};
  return { groups: data.groups ?? [], totalNarrators: data.total_narrators ?? 0 };
}

/** POST /narrators/merge: starts a books.dedup.narrator-merge run and returns its id. */
export async function startNarratorMerge(keepId: number, mergeIds: number[]): Promise<string> {
  const response = await apiFetch(`${API_BASE}/narrators/merge`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ keep_id: keepId, merge_ids: mergeIds }),
  });
  if (!response.ok) throw await failure(response, 'Failed to start the narrator merge');
  const body = await response.json();
  const data = body.data ?? body ?? {};
  return String(data.operation_id ?? data.id ?? '');
}
