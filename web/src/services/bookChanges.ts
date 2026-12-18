// file: web/src/services/bookChanges.ts
// guid: a2b46131-c2e2-45fe-9153-3dd6857b7f1a

type BookChangeKind = 'created' | 'updated' | 'deleted';

export const BOOK_CHANGED_TOPIC = 'books.book.changed.v1';
/** The legacy coalescer's window (internal/server: NewBookChangeCoalescer(250ms)). */
export const BOOK_CHANGE_WINDOW_MS = 250;
/** The legacy coalescer's batch bound (BooksChangedMaxIDs). */
export const BOOK_CHANGE_MAX_IDS = 500;

/** One kind, many ids: the shape Library's applyBooksChanged takes (BooksChangedEvent). */
export interface BookChangeBatch {
  kind: BookChangeKind;
  ids: string[];
}

export type BookChangeBatchHandler = (batch: BookChangeBatch) => void;

export interface BookChangeBatcherOptions {
  windowMs?: number;
  maxIds?: number;
  /** A batch handler threw; the remaining batches are still delivered. Defaults to console.error. */
  onError?: (err: unknown, batch: BookChangeBatch) => void;
}

export interface BookChangeBatcher {
  /** Record one book's change; arms the window on the first change of a window. */
  add(kind: BookChangeKind, id: string): void;
  /** Deliver everything pending now and re-open the window. */
  flush(): void;
  /**
   * Drop everything pending without delivering it (a refetch now covers it). Called from
   * inside the batch handler, it also drops the rest of the flush that is delivering.
   */
  clear(): void;
  /** clear() and stop: later adds are ignored and no timer is left behind. */
  dispose(): void;
}

const defaultOnError = (err: unknown) => console.error('book change batch handler threw', err);

const FLUSH_ORDER: readonly BookChangeKind[] = ['deleted', 'created', 'updated'];
const KINDS: ReadonlySet<string> = new Set<BookChangeKind>(FLUSH_ORDER);

export function createBookChangeBatcher(
  onBatch: BookChangeBatchHandler,
  options: BookChangeBatcherOptions = {},
): BookChangeBatcher {
  const windowMs = options.windowMs ?? BOOK_CHANGE_WINDOW_MS;
  const maxIds = Math.max(1, options.maxIds ?? BOOK_CHANGE_MAX_IDS);
  const onError = options.onError ?? defaultOnError;
  let pending = new Map<BookChangeKind, Set<string>>();
  let timer: ReturnType<typeof setTimeout> | null = null;
  let disposed = false;
  // Bumped by clear(): a flush that is still delivering when its handler clears (the
  // consumer issued its refetch from inside onBatch) stops, because what it has not
  // delivered yet is covered by that refetch too (#4813 r2 n-d).
  let epoch = 0;

  const setOf = (kind: BookChangeKind) => {
    let set = pending.get(kind);
    if (!set) {
      set = new Set();
      pending.set(kind, set);
    }
    return set;
  };

  const cancelTimer = () => {
    if (timer) clearTimeout(timer);
    timer = null;
  };

  const flush = () => {
    cancelTimer();
    const batch = pending;
    pending = new Map();
    const mine = epoch;
    for (const kind of FLUSH_ORDER) {
      const ids = [...(batch.get(kind) ?? [])].sort();
      for (let start = 0; start < ids.length; start += maxIds) {
        // A handler disposed or cleared it: deliver nothing more of this flush.
        if (disposed || epoch !== mine) return;
        const b: BookChangeBatch = { kind, ids: ids.slice(start, start + maxIds) };
        try {
          onBatch(b);
        } catch (err) {
          onError(err, b);
        }
      }
    }
  };

  return {
    add(kind, id) {
      if (disposed || id === '') return;
      if (kind === 'deleted') {
        pending.get('created')?.delete(id);
        pending.get('updated')?.delete(id);
      } else if (kind === 'updated') {
        if (pending.get('created')?.has(id) || pending.get('deleted')?.has(id)) return;
      }
      setOf(kind).add(id);
      timer ??= setTimeout(flush, windowMs);
    },
    flush,
    clear() {
      epoch++;
      cancelTimer();
      pending = new Map();
    },
    dispose() {
      disposed = true;
      cancelTimer();
      pending = new Map();
    },
  };
}

/** The frame's `{kind, id}` when it is well formed, else null (05-realtime 4.7). */
export function parseBookChange(data: unknown): { kind: BookChangeKind; id: string } | null {
  if (typeof data !== 'object' || data === null) return null;
  const { kind, id } = data as { kind?: unknown; id?: unknown };
  if (typeof kind !== 'string' || !KINDS.has(kind)) return null;
  if (typeof id !== 'string' || id === '') return null;
  return { kind: kind as BookChangeKind, id };
}
