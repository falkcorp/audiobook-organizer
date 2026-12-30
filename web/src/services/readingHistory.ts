// file: web/src/services/readingHistory.ts
// guid: 70fcc7b7-2942-4a77-bf6a-770e436809ff

export type ReadingHistoryFormat = 'csv' | 'json';

/** The download address of the signed-in person's reading history, dates in their time zone. */
export function readingHistoryUrl({
  format,
  status = 'finished',
}: {
  format: ReadingHistoryFormat;
  status?: string;
}): string {
  const params = new URLSearchParams({ status, format, download: '1' });
  const tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
  if (tz) params.set('tz', tz);
  return `/api/v1/me/reading-history?${params.toString()}`;
}
