// file: web/src/modules/books/pages/booksShellSetup.tsx
// guid: 4b1d98e7-947f-4bc5-b16b-400833b6fd9b

// The shell-side pieces of books' first-run setup (SetupContribution, seams.d/F9-03-prep-pages.md):
// a children-only provider around the shell wizard, the library-path step's "Next" rule, and the
// finish hook. The steps and the state are the same ones ABO's own wizard uses (booksSetup.ts).

import type { ReactNode } from 'react';
import { BooksSetupProvider } from './BooksSetupProvider';
import { useBooksSetup } from './booksSetupContext';

const noop = () => {};

/**
 * Wraps the shell's wizard only while it is shown, so the setup draft is not loaded on every page.
 * The shell closes the wizard itself after Complete, so books' own onComplete has nothing to do.
 */
export function BooksShellSetupProvider({ children }: { children: ReactNode }) {
  return (
    <BooksSetupProvider open onComplete={noop}>
      {children}
    </BooksSetupProvider>
  );
}

/** The library path is the one step that holds the way forward. */
export function useLibraryPathCanProceed(): boolean {
  return useBooksSetup().canProceed('library-path');
}

/** Saves the setup; a rejection is shown by the shell wizard. */
export function useBooksSetupFinish(): () => Promise<void> {
  return useBooksSetup().finish;
}
