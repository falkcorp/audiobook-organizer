// file: web/src/lib/fetchBooksByIds.ts
// guid: 7acb3be5-21a8-4bd2-82cb-f16ba4404c34
//
// fetchBooksByIds resolves member book IDs to full Book records in bounded batches
// (a group can hold dozens of files; don't fire dozens of concurrent requests). A
// member that was hard-deleted since the hold was created simply resolves to
// undefined -- the row still renders from its file path. Shared by the desktop
// regroup spine and the phone review cards.

import { getBook, type Book } from '../services/api';

export async function fetchBooksByIds(
  ids: string[],
  signal: AbortSignal
): Promise<Map<string, Book>> {
  const out = new Map<string, Book>();
  const unique = Array.from(new Set(ids.filter((id) => id)));
  const BATCH = 6;
  for (let i = 0; i < unique.length; i += BATCH) {
    if (signal.aborted) break;
    const slice = unique.slice(i, i + BATCH);
    const results = await Promise.allSettled(slice.map((id) => getBook(id)));
    results.forEach((r, j) => {
      if (r.status === 'fulfilled' && r.value) out.set(slice[j], r.value);
    });
  }
  return out;
}
