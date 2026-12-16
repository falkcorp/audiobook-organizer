// file: web/src/modules/books/pages/booksSettingsSession.tsx
// guid: 60b5a0aa-005e-4345-9d5d-4298fd9a337b

// Books' settingsSession for the shell's Settings page (seams.d/F9-03-prep-pages.md): one
// shared form for every books panel, kept across panel switches. The shell guards leaving
// a dirty form, so the session's state runs with its own guard off, and the shell draws
// the panel list, so the floating save of ABO's tab page is not rendered here.

import { useMemo, type ReactNode } from 'react';
import type { SettingsSession, SettingsSessionContribution } from '@mediacore/shell';
import { BooksSettingsBanners } from './BooksSettingsBanners';
import { BooksSettingsDialogs } from './BooksSettingsDialogs';
import { BooksSettingsFooter } from './BooksSettingsFooter';
import { BooksSettingsContext, useBooksSettings } from './booksSettingsContext';
import { useBooksSettingsState } from './useBooksSettingsState';

/** What a save that stopped on a field error or a refused request rejects with. */
export const BOOKS_SETTINGS_NOT_SAVED =
  'Audiobook settings were not saved. Check the highlighted fields.';

export function BooksSettingsSessionProvider({ children }: { children: ReactNode }) {
  const state = useBooksSettingsState({ guardNavigation: false });
  return <BooksSettingsContext.Provider value={state}>{children}</BooksSettingsContext.Provider>;
}

export function useBooksSettingsSession(): SettingsSession {
  const { hasUnsavedChanges, handleSave, savedSettings, setSettings } = useBooksSettings();
  return useMemo(
    () => ({
      dirty: hasUnsavedChanges,
      save: async () => {
        if (!(await handleSave())) throw new Error(BOOKS_SETTINGS_NOT_SAVED);
      },
      discard: () => {
        if (savedSettings) setSettings(savedSettings);
      },
    }),
    [hasUnsavedChanges, handleSave, savedSettings, setSettings]
  );
}

export const booksSettingsSession: SettingsSessionContribution = {
  Provider: BooksSettingsSessionProvider,
  useSession: useBooksSettingsSession,
  Banners: BooksSettingsBanners,
  Footer: BooksSettingsFooter,
  Dialogs: BooksSettingsDialogs,
};
