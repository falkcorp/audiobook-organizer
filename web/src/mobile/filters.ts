// file: web/src/mobile/filters.ts
// guid: 5e5c239d-0766-4238-b0ef-61b7cda738d2
//
// Filter state for the phone queues (Apply, Review, Dupes). Each screen keeps
// its filters in localStorage so a home-screen app that iOS evicted and
// relaunched comes back on the same view, and counts how many differ from the
// defaults so the collapsed panel can say "2 active" without being opened.

import { useCallback, useState } from 'react';
import type { DedupBand } from '../services/api';
import type { DedupLayer } from '../components/review/lanes/useDupesLane';

const PREFIX = 'mobile.filters.';

function read<T extends object>(key: string, defaults: T): T {
  try {
    const raw = window.localStorage.getItem(PREFIX + key);
    if (!raw) return defaults;
    const saved = JSON.parse(raw) as Partial<T>;
    // Only keys the current defaults know, with the same type: a filter that
    // was renamed or retyped since it was saved falls back to its default.
    const out = { ...defaults };
    for (const k of Object.keys(defaults) as Array<keyof T>) {
      const v = saved[k];
      if (
        v !== undefined &&
        (v === null || defaults[k] === null || typeof v === typeof defaults[k])
      ) {
        out[k] = v as T[keyof T];
      }
    }
    return out;
  } catch {
    return defaults;
  }
}

/** usePersistedFilters is useState for a filter object, saved under `key`. */
export function usePersistedFilters<T extends object>(
  key: string,
  defaults: T
): [T, (patch: Partial<T>) => void, () => void] {
  const [value, setValue] = useState<T>(() => read(key, defaults));
  const save = (next: T) => {
    try {
      window.localStorage.setItem(PREFIX + key, JSON.stringify(next));
    } catch {
      // Private mode or a full quota: the filter still works for this visit.
    }
  };
  const set = useCallback(
    (patch: Partial<T>) =>
      setValue((cur) => {
        const next = { ...cur, ...patch };
        save(next);
        return next;
      }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [key]
  );
  const reset = useCallback(() => {
    save(defaults);
    setValue(defaults);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key]);
  return [value, set, reset];
}

/** activeCount is how many fields differ from their defaults. */
export function activeCount<T extends object>(value: T, defaults: T): number {
  return (Object.keys(defaults) as Array<keyof T>).filter((k) => value[k] !== defaults[k]).length;
}

// ---- Apply (the cached metadata review query) ----

export interface ApplyFilters {
  /** The Title box, in the Library search grammar (same as the desktop rail). */
  q: string;
  /** A provider id, or '' for every provider. */
  source: string;
  /** Minimum match score on the desktop's scale (score x 100). */
  minScore: number;
  sort: 'confidence' | 'title';
  hideRuntime: boolean;
  hideMultiBook: boolean;
  matchLanguage: boolean;
  hasTranscription: boolean;
  transcriptionMatched: boolean;
  transcriptionRuntimeFlagged: boolean;
}

/** The phone's defaults: whole-book matches only, best first (the queue as it shipped). */
export const APPLY_DEFAULTS: ApplyFilters = {
  q: '',
  source: '',
  minScore: 0,
  sort: 'confidence',
  hideRuntime: true,
  hideMultiBook: true,
  matchLanguage: false,
  hasTranscription: false,
  transcriptionMatched: false,
  transcriptionRuntimeFlagged: false,
};

/** The providers the desktop rail offers, in its order. */
export const APPLY_PROVIDERS: Array<{ id: string; label: string }> = [
  { id: 'audible', label: 'Audible' },
  { id: 'google_books', label: 'Google Books' },
  { id: 'openlibrary', label: 'Open Library' },
];

// ---- Review (held review-queue items) ----

export interface ReviewFilters {
  /** A review kind, or '' for every kind. */
  kind: string;
  /** A suggested action, or '' for every one. */
  action: string;
  q: string;
}

export const REVIEW_DEFAULTS: ReviewFilters = { kind: '', action: '', q: '' };

// ---- Dupes (book dedup pairs) ----

export interface DupesFilters {
  q: string;
  band: DedupBand | '';
  layer: DedupLayer | '';
  bothUnmatched: boolean;
}

export const DUPES_DEFAULTS: DupesFilters = { q: '', band: '', layer: '', bothUnmatched: false };

export const DUPES_LAYER_LABELS: Record<DedupLayer, string> = {
  exact: 'Exact',
  acoustid: 'Acoustic',
  embedding: 'Embedding',
  book_signature: 'Book signature',
  metadata_hash_match: 'Metadata hash',
  llm: 'LLM',
  manual: 'Manual',
};
