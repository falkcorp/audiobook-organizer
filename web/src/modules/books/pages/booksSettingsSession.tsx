// file: web/src/modules/books/pages/booksSettingsSession.tsx
// guid: 60b5a0aa-005e-4345-9d5d-4298fd9a337b

// Books' settingsSession for the shell's Settings page (seams.d/F9-03-prep-pages.md): one
// shared form for every books panel, kept across panel switches. The shell guards leaving
// a dirty form and draws the panel list. Books' Footer replaces the shell's Save / Discard
// bar, so the Footer carries its own Discard (useDiscardBooksSettings, as the session's discard).

import { useMemo, type ReactNode } from 'react';
import type { SettingsSession, SettingsSessionContribution } from '@mediacore/shell';
import { BooksSettingsBanners } from './BooksSettingsBanners';
import { BooksSettingsDialogs } from './BooksSettingsDialogs';
import { BooksSettingsFooter } from './BooksSettingsFooter';
import { BooksSettingsContext, useBooksSettings, useDiscardBooksSettings } from './booksSettingsContext';
import { useBooksSettingsState } from './useBooksSettingsState';

/** What a save that stopped on a field error or a refused request rejects with. */
export const BOOKS_SETTINGS_NOT_SAVED =
  'Audiobook settings were not saved. Check the highlighted fields.';

export function BooksSettingsSessionProvider({ children }: { children: ReactNode }) {
  const state = useBooksSettingsState();
  return <BooksSettingsContext.Provider value={state}>{children}</BooksSettingsContext.Provider>;
}

export function useBooksSettingsSession(): SettingsSession {
  const { hasUnsavedChanges, handleSave } = useBooksSettings();
  const discard = useDiscardBooksSettings();
  return useMemo(
    () => ({
      dirty: hasUnsavedChanges,
      save: async () => {
        if (!(await handleSave())) throw new Error(BOOKS_SETTINGS_NOT_SAVED);
      },
      discard,
    }),
    [hasUnsavedChanges, handleSave, discard]
  );
}

export const booksSettingsSession: SettingsSessionContribution = {
  Provider: BooksSettingsSessionProvider,
  useSession: useBooksSettingsSession,
  Banners: BooksSettingsBanners,
  Footer: BooksSettingsFooter,
  Dialogs: BooksSettingsDialogs,
};
