// file: web/src/components/review/seriesAssignment.ts
// guid: b3b92503-b125-49ba-9990-23e21b8c2783

import type { Book } from '../../services/api';

export function position(value?: string | number) {
  const text = String(value ?? '').trim();
  return /^\d+(?:\.\d+)?$/.test(text) ? Number(text) : undefined;
}

export function volumeNumber(
  book: Pick<Book, 'title' | 'series_position' | 'series_position_raw' | 'series_sequence'>
) {
  const tagged =
    position(book.series_position) ??
    position(book.series_position_raw) ??
    position(book.series_sequence);
  if (tagged !== undefined) return tagged;
  const label = book.title.match(
    /(?:\b(?:volume|vol\.?|book|novella)\s*#?|#)\s*(\d+(?:\.\d+)?)\b/i
  );
  return position(label?.[1] ?? book.title.match(/^\s*(\d+(?:\.\d+)?)\s*[-–—]/)?.[1]);
}

export function runtimeWarning(local?: number, expected?: number) {
  if (!local || !expected || Math.abs(local - expected) <= expected * 0.2) return '';
  const ratio = local / expected;
  return ratio >= 1.95 && Math.abs(ratio - Math.round(ratio)) <= 0.05
    ? 'Runtime differs by more than 20%. This file may hold several volumes.'
    : 'Runtime differs by more than 20%.';
}
