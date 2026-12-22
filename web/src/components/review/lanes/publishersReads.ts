// file: web/src/components/review/lanes/publishersReads.ts
// guid: 5dd38298-55cc-475b-8505-e771a6725984
//
// The Publishers sub-view's reads and its one write (publisher_dupes.go on the
// server). Same shape as authorsReads.ts: apiFetch with a signal and a deadline.

import { apiFetch } from '../../../utils/apiFetch';

const API_BASE = '/api/v1';
const READ_TIMEOUT_MS = 60_000;

export interface PublisherRef {
  id: number;
  name: string;
  book_count: number;
  /** The texts books carry for it, most used first. */
  written?: { text: string; book_count: number }[];
}

export interface PublisherGroup {
  canonical: PublisherRef;
  variants: PublisherRef[];
  book_count: number;
  /** Differ only in case, punctuation or a company ending; false = needs a look. */
  exact?: boolean;
}

export interface PublisherGroupsResponse {
  groups: PublisherGroup[];
  totalPublishers: number;
}

async function failure(response: Response, fallback: string): Promise<Error> {
  const body = await response.json().catch(() => ({}));
  const message =
    typeof (body as { error?: unknown }).error === 'string'
      ? (body as { error: string }).error
      : '';
  return new Error(message || `${fallback} (HTTP ${response.status})`);
}

/** GET /publishers/duplicates (refresh recomputes instead of answering from the cache). */
export async function fetchPublisherGroups(
  signal: AbortSignal,
  refresh = false
): Promise<PublisherGroupsResponse> {
  const response = await apiFetch(
    `${API_BASE}/publishers/duplicates${refresh ? '?refresh=1' : ''}`,
    {
      signal,
      timeoutMs: READ_TIMEOUT_MS,
    }
  );
  if (!response.ok) throw await failure(response, 'Failed to fetch duplicate publishers');
  const body = await response.json();
  const data = body.data ?? body ?? {};
  return { groups: data.groups ?? [], totalPublishers: data.total_publishers ?? 0 };
}

/** POST /publishers/merge: starts a books.dedup.publisher-merge run and returns its id. */
export async function startPublisherMerge(keepId: number, mergeIds: number[], name: string): Promise<string> {
  const response = await apiFetch(`${API_BASE}/publishers/merge`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ keep_id: keepId, merge_ids: mergeIds, name }),
  });
  if (!response.ok) throw await failure(response, 'Failed to start the publisher merge');
  const body = await response.json();
  const data = body.data ?? body ?? {};
  return String(data.operation_id ?? data.id ?? '');
}
