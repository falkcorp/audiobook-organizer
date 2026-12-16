// file: web/src/hooks/useContentPreferences.ts
// guid: 61e8907d-2abb-4345-9e36-6738c8bd4172

import { useCallback, useEffect, useState } from 'react';
import {
  getContentPreferences,
  putContentPreferences,
  type ContentPreferences,
} from '../services/bookAudience';

/**
 * The caller's content preferences, read once per mount. `prefs` is null until
 * loaded and stays null when the read fails, so owner-only controls stay hidden
 * unless the server said the caller sees everything.
 */
export function useContentPreferences() {
  const [prefs, setPrefs] = useState<ContentPreferences | null>(null);
  useEffect(() => {
    let live = true;
    getContentPreferences()
      .then((p) => {
        if (live) setPrefs(p);
      })
      .catch(() => {
        if (live) setPrefs(null);
      });
    return () => {
      live = false;
    };
  }, []);
  const setShowExplicit = useCallback(async (on: boolean) => {
    setPrefs(await putContentPreferences(on));
  }, []);
  return { prefs, setShowExplicit };
}
