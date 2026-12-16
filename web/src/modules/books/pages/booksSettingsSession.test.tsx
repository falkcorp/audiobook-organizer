// file: web/src/modules/books/pages/booksSettingsSession.test.tsx
// guid: bc865bbf-11a3-4c46-9eea-e343e942bf5d

import { renderHook, act } from '@testing-library/react';
import type { ReactNode } from 'react';
import { describe, expect, it, vi } from 'vitest';
import {
  BooksSettingsContext,
  useBooksSettings,
  type BooksSettingsState,
} from './booksSettingsContext';
import { BOOKS_SETTINGS_NOT_SAVED, useBooksSettingsSession } from './booksSettingsSession';

function withState(state: Partial<BooksSettingsState>) {
  return ({ children }: { children: ReactNode }) => (
    <BooksSettingsContext.Provider value={state as BooksSettingsState}>
      {children}
    </BooksSettingsContext.Provider>
  );
}

describe('useBooksSettingsSession', () => {
  it('is dirty exactly when the form differs from what is saved', () => {
    const { result } = renderHook(() => useBooksSettingsSession(), {
      wrapper: withState({ hasUnsavedChanges: false, handleSave: vi.fn(), setSettings: vi.fn() }),
    });
    expect(result.current.dirty).toBe(false);
    const dirty = renderHook(() => useBooksSettingsSession(), {
      wrapper: withState({ hasUnsavedChanges: true, handleSave: vi.fn(), setSettings: vi.fn() }),
    });
    expect(dirty.result.current.dirty).toBe(true);
  });

  it('resolves a save the form accepted and rejects one it refused', async () => {
    const ok = renderHook(() => useBooksSettingsSession(), {
      wrapper: withState({
        hasUnsavedChanges: true,
        handleSave: vi.fn(async () => true),
        setSettings: vi.fn(),
      }),
    });
    await expect(ok.result.current.save()).resolves.toBeUndefined();

    const refused = renderHook(() => useBooksSettingsSession(), {
      wrapper: withState({
        hasUnsavedChanges: true,
        handleSave: vi.fn(async () => false),
        setSettings: vi.fn(),
      }),
    });
    await expect(refused.result.current.save()).rejects.toThrow(BOOKS_SETTINGS_NOT_SAVED);
  });

  it('discards back to the saved form, and does nothing before one loaded', () => {
    const saved = { libraryPath: '/srv/books' } as unknown as BooksSettingsState['savedSettings'];
    const setSettings = vi.fn();
    const { result } = renderHook(() => useBooksSettingsSession(), {
      wrapper: withState({
        hasUnsavedChanges: true,
        handleSave: vi.fn(),
        savedSettings: saved,
        setSettings,
      }),
    });
    act(() => result.current.discard());
    expect(setSettings).toHaveBeenCalledWith(saved);

    const notLoaded = vi.fn();
    const early = renderHook(() => useBooksSettingsSession(), {
      wrapper: withState({
        hasUnsavedChanges: false,
        handleSave: vi.fn(),
        savedSettings: null,
        setSettings: notLoaded,
      }),
    });
    act(() => early.result.current.discard());
    expect(notLoaded).not.toHaveBeenCalled();
  });

  // From components/settings/settingsFrame.test.tsx (deleted with ABO's Settings page at F9-03).
  it('refuses to read the settings outside the session provider', () => {
    const spy = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    expect(() => renderHook(() => useBooksSettings())).toThrow(/BooksSettingsSessionProvider/);
    spy.mockRestore();
  });
});
