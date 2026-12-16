// file: web/src/modules/books/pages/booksSettingsContext.ts
// guid: d6a1e71a-4f25-4ce5-9127-982bf58d31aa

import { createContext, useCallback, useContext } from 'react';
import type { useBooksSettingsState } from './useBooksSettingsState';

export type BooksSettingsState = ReturnType<typeof useBooksSettingsState>;

export const BooksSettingsContext = createContext<BooksSettingsState | null>(null);

export function useBooksSettings(): BooksSettingsState {
  const value = useContext(BooksSettingsContext);
  if (!value) throw new Error('useBooksSettings must be used inside BooksSettingsSessionProvider');
  return value;
}

/**
 * Reverts unsaved edits to the last loaded or saved config. Does nothing before a config
 * has loaded. Shared by the session's discard (the shell's leave prompt) and the Footer.
 */
export function useDiscardBooksSettings(): () => void {
  const { savedSettings, setSettings } = useBooksSettings();
  return useCallback(() => {
    if (savedSettings) setSettings(savedSettings);
  }, [savedSettings, setSettings]);
}
