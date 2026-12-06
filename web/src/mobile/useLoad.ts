// file: web/src/mobile/useLoad.ts
// version: 1.0.0
// guid: c6bb77b9-b284-489b-8d0b-ae77144ccb1f
// last-edited: 2026-12-06
//
// A small load/reload hook for the mobile screens. Each screen reads one or two
// endpoints and re-reads after an action, so a store would be overkill. A stale
// response (one that lands after a newer reload started, or after unmount) is
// dropped rather than written over fresher state.

import { useCallback, useEffect, useState } from 'react';

export interface LoadState<T> {
  data: T | undefined;
  error: string | undefined;
  loading: boolean;
  reload: () => void;
}

/**
 * useLoad runs `load` on mount, whenever a value in `deps` changes, and on
 * reload(). The last good data stays visible while a reload is in flight, so a
 * list does not blank on every refresh. `loading` is derived (the settled
 * result's key differs from the current one) rather than set inside the
 * effect.
 */
export function useLoad<T>(load: (signal: AbortSignal) => Promise<T>, deps: unknown[] = []): LoadState<T> {
  const [tick, setTick] = useState(0);
  const key = [tick, ...deps].map(String).join('\u0000');
  const [res, setRes] = useState<{ key: string; data?: T; error?: string }>({ key: '' });

  useEffect(() => {
    const ctrl = new AbortController();
    load(ctrl.signal).then(
      (data) => {
        if (!ctrl.signal.aborted) setRes({ key, data });
      },
      (e: unknown) => {
        if (!ctrl.signal.aborted) setRes((prev) => ({ key, data: prev.data, error: errorText(e) }));
      }
    );
    return () => ctrl.abort();
    // `load` is an inline closure at every call site; `key` captures what it
    // reads (deps) plus reload ticks, so re-running on each new closure would
    // refetch on every render.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key]);

  const reload = useCallback(() => setTick((t) => t + 1), []);
  return { data: res.data, error: res.error, loading: res.key !== key, reload };
}

/** errorText turns a thrown value into one line for a toast or an Alert. */
export function errorText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}
