// file: web/src/modules/books/BooksAppProviders.test.tsx
// guid: 13db46e5-36f6-49f2-8d4a-ec222634d8d4
import { act, fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { beforeEach, describe, expect, it, vi } from 'vitest';

const shellAuth = vi.hoisted(() => ({ current: { status: 'authenticated', user: { id: 'u1' } } as { status: string; user: { id: string } | null } }));
const legacyAuth = vi.hoisted(() => ({ current: { initialized: true, requiresAuth: true, isAuthenticated: true } }));
const mounts = vi.hoisted(() => ({ auth: 0 }));
const ops = vi.hoisted(() => ({ startLiveUpdates: vi.fn(), stopLiveUpdates: vi.fn(), loadFromServer: vi.fn(async () => {}) }));
const review = vi.hoisted(() => ({ startPolling: vi.fn(), stopPolling: vi.fn() }));

vi.mock('@mediacore/shell', () => ({ useAuth: () => shellAuth.current }));
vi.mock('../../contexts/AuthContext', async () => {
  const { useEffect } = await import('react');
  return {
    AuthProvider: ({ children }: { children: React.ReactNode }) => {
      useEffect(() => {
        mounts.auth += 1;
      }, []);
      return <>{children}</>;
    },
    useAuth: () => legacyAuth.current,
  };
});
vi.mock('../../components/toast/ToastProvider', () => ({ ToastProvider: ({ children }: { children: React.ReactNode }) => <>{children}</> }));
vi.mock('../../components/operations/OperationTrackerProvider', () => ({
  OperationTrackerProvider: ({ children }: { children: React.ReactNode }) => <>{children}</>,
}));
vi.mock('../../components/ServerShutdown', () => ({
  ServerShutdown: ({ watch }: { watch: boolean }) => <div data-testid="shutdown" data-watch={String(watch)} />,
}));
vi.mock('../../stores/useOperationsStore', () => ({ useOperationsStore: { getState: () => ops } }));
vi.mock('../../stores/useReviewStore', () => ({ useReviewStore: { getState: () => review } }));

import { BooksAppProviders } from './BooksAppProviders';

function renderAt(path = '/') {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <BooksAppProviders>
        <Routes>
          <Route path="/" element={<p>home</p>} />
          <Route path="/library" element={<p>library page</p>} />
        </Routes>
      </BooksAppProviders>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  vi.clearAllMocks();
  mounts.auth = 0;
  shellAuth.current = { status: 'authenticated', user: { id: 'u1' } };
  legacyAuth.current = { initialized: true, requiresAuth: true, isAuthenticated: true };
});

describe('BooksAppProviders', () => {
  it('starts the operations feed and the review poll for a signed-in session, and stops them on unmount', () => {
    const { unmount } = renderAt();
    expect(screen.getByText('home')).toBeInTheDocument();
    expect(ops.startLiveUpdates).toHaveBeenCalledTimes(1);
    expect(ops.loadFromServer).toHaveBeenCalledTimes(1);
    expect(review.startPolling).toHaveBeenCalledTimes(1);
    expect(screen.getByTestId('shutdown')).toHaveAttribute('data-watch', 'true');
    unmount();
    expect(ops.stopLiveUpdates).toHaveBeenCalledTimes(1);
    expect(review.stopPolling).toHaveBeenCalledTimes(1);
  });

  it('starts nothing and does not watch for a shutdown while signed out', () => {
    legacyAuth.current = { initialized: true, requiresAuth: true, isAuthenticated: false };
    renderAt();
    expect(ops.startLiveUpdates).not.toHaveBeenCalled();
    expect(review.startPolling).not.toHaveBeenCalled();
    expect(screen.getByTestId('shutdown')).toHaveAttribute('data-watch', 'false');
  });

  it('opens the shortcuts dialog on "?" and leaves the "g" chords to the shell', () => {
    renderAt();
    fireEvent.keyDown(window, { key: 'g' });
    fireEvent.keyDown(window, { key: 'l' });
    expect(screen.getByText('home')).toBeInTheDocument();
    fireEvent.keyDown(window, { key: '?' });
    expect(screen.getByRole('dialog')).toBeInTheDocument();
    expect(screen.queryByText('Go to Library')).not.toBeInTheDocument();
    expect(screen.getByText('Focus search input')).toBeInTheDocument();
  });

  it("remounts ABO's AuthProvider when the shell's session changes, so it reads the new one", () => {
    shellAuth.current = { status: 'anonymous', user: null };
    const { rerender } = renderAt();
    expect(mounts.auth).toBe(1);
    shellAuth.current = { status: 'authenticated', user: { id: 'u1' } };
    act(() => {
      rerender(
        <MemoryRouter>
          <BooksAppProviders>
            <p>home</p>
          </BooksAppProviders>
        </MemoryRouter>,
      );
    });
    expect(mounts.auth).toBe(2);
  });
});
