// file: web/src/components/profile/useLoaded.ts
// guid: 1b6c2f0d-7e0a-4a55-9b27-5d3e8c9a4f62

import { useCallback, useEffect, useState } from 'react';

/** Loads once on mount and again on `reload`; keeps the last data when a reload fails. */
export function useLoaded<T>(load: () => Promise<T>) {
  const [data, setData] = useState<T | null>(null);
  const [error, setError] = useState('');
  const [version, setVersion] = useState(0);
  const reload = useCallback(() => setVersion((v) => v + 1), []);

  useEffect(() => {
    let cancelled = false;
    load().then(
      (got) => {
        if (cancelled) return;
        setData(got);
        setError('');
      },
      (err: unknown) => {
        if (!cancelled) setError(err instanceof Error ? err.message : 'Failed to load');
      }
    );
    return () => {
      cancelled = true;
    };
  }, [load, version]);

  return { data, error, reload };
}
