// file: web/src/services/readingHistory.ts
// guid: 70fcc7b7-2942-4a77-bf6a-770e436809ff

import { unwrapData } from '@mediacore/api-client';
import { apiFetch } from '../utils/apiFetch';
import { apiErrorFromResponse } from '../utils/signInRequired';

export type ReadingHistoryFormat = 'csv' | 'json';

/** Every status a started book can have, for `status`. */
export const ALL_READ_STATUSES = 'finished,in_progress,abandoned';

/** The download address of a reading history, the signed-in person's unless `userId` names another (admins). Dates are in the reader's time zone. */
export function readingHistoryUrl({
  format,
  status = 'finished',
  userId,
}: {
  format: ReadingHistoryFormat;
  status?: string;
  userId?: string;
}): string {
  const params = new URLSearchParams({ status, format, download: '1' });
  const tz = localTimeZone();
  if (tz) params.set('tz', tz);
  const whose = userId === undefined ? 'me' : `users/${encodeURIComponent(userId)}`;
  return `/api/v1/${whose}/reading-history?${params.toString()}`;
}

function localTimeZone(): string | undefined {
  return Intl.DateTimeFormat().resolvedOptions().timeZone;
}

/** A name, or a period (`2026-01`, `2026`), and how many finished books it has. */
export interface ReadingCount {
  name: string;
  count: number;
}

export interface ReadingStats {
  finished: number;
  in_progress: number;
  abandoned: number;
  finished_elsewhere: number;
  heard_seconds: number;
  unknown_length: number;
  by_month: ReadingCount[];
  by_year: ReadingCount[];
  undated: number;
  top_authors: ReadingCount[];
  top_narrators: ReadingCount[];
  top_series: ReadingCount[];
  recent: {
    book_id?: string;
    title: string;
    authors?: string[];
    status: string;
    progress_pct: number;
    last_activity_at?: string;
  }[];
  missing_books: number;
  unreadable: number;
}

export async function getReadingStats(): Promise<ReadingStats> {
  const tz = localTimeZone();
  const resp = await apiFetch(
    `/api/v1/me/reading-stats${tz ? `?tz=${encodeURIComponent(tz)}` : ''}`
  );
  if (!resp.ok) throw await apiErrorFromResponse(resp, 'Failed to load your listening statistics');
  return unwrapData<ReadingStats>(await resp.json());
}
