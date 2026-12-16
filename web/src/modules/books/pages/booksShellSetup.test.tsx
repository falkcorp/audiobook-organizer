// file: web/src/modules/books/pages/booksShellSetup.test.tsx
// guid: 2b1b91f7-5a76-460f-9e96-7c8e693e52fe

import { renderHook } from '@testing-library/react';
import type { ReactNode } from 'react';
import { describe, expect, it, vi } from 'vitest';
import { booksModule } from '../module';
import { booksSetup } from './booksSetup';
import { BooksSetupContext, type BooksSetupState } from './booksSetupContext';
import { useBooksSetupFinish, useLibraryPathCanProceed } from './booksShellSetup';

function withState(state: Partial<BooksSetupState>) {
  return ({ children }: { children: ReactNode }) => (
    <BooksSetupContext.Provider value={state as BooksSetupState}>
      {children}
    </BooksSetupContext.Provider>
  );
}

describe('books setup for the shell wizard', () => {
  it("offers the same steps, in the same order and with the same titles, as ABO's wizard", () => {
    const shell = (booksModule.setup?.steps ?? []).map((s) => [s.id, s.title]);
    expect(shell).toEqual(booksSetup.steps.map((s) => [s.id, s.title]));
    expect(booksModule.setup?.isRequired).toBe(booksSetup.isRequired);
  });

  it("holds Next on the library path step by the same rule as ABO's wizard", () => {
    const canProceed = vi.fn((id: string) => id !== 'library-path');
    const { result } = renderHook(() => useLibraryPathCanProceed(), {
      wrapper: withState({ canProceed }),
    });
    expect(result.current).toBe(false);
    expect(canProceed).toHaveBeenCalledWith('library-path');
    const step = booksModule.setup?.steps.find((s) => s.id === 'library-path');
    expect(step?.useCanProceed).toBe(useLibraryPathCanProceed);
  });

  it('finishes with the throwing apply, not the alerting complete', async () => {
    const finish = vi.fn(async () => {
      throw new Error('root_dir: not a directory');
    });
    const complete = vi.fn();
    const { result } = renderHook(() => useBooksSetupFinish(), {
      wrapper: withState({ finish, complete }),
    });
    await expect(result.current()).rejects.toThrow('root_dir: not a directory');
    expect(complete).not.toHaveBeenCalled();
  });
});
