// file: web/src/modules/books/BooksAppProviders.tsx
// guid: c70e1d81-c81b-4305-bc0d-877cbeff723e
import { useCallback, useEffect, useState, type ReactNode } from 'react';
import { KeyboardShortcutsDialog } from '@mediacore/ui-kit';
import { useAuth as useShellAuth } from '@mediacore/shell';
import { AuthProvider, useAuth } from '../../contexts/AuthContext';
import { ToastProvider } from '../../components/toast/ToastProvider';
import { OperationTrackerProvider } from '../../components/operations/OperationTrackerProvider';
import { FlushOnNavigate } from '../../components/FlushOnNavigate';
import { ServerShutdown } from '../../components/ServerShutdown';
import { useOperationsStore } from '../../stores/useOperationsStore';
import { useReviewStore } from '../../stores/useReviewStore';
import {
  SEARCH_AND_HELP_SHORTCUTS,
  useKeyboardShortcuts,
} from '../../hooks/useKeyboardShortcuts';

/**
 * What App.tsx does for a signed-in session that is not a page: the operations
 * feed (bell, Activity), the review-queue count poll, the server-shutdown
 * overlay, and the "/", Ctrl+K and "?" shortcuts. The shell owns the "g <key>"
 * chords, so they are off here.
 */
function BooksSession() {
  const auth = useAuth();
  const live = auth.initialized && !(auth.requiresAuth && !auth.isAuthenticated);
  const [helpOpen, setHelpOpen] = useState(false);
  const openHelp = useCallback(() => setHelpOpen(true), []);
  useKeyboardShortcuts({ onShowHelp: openHelp, goKeys: false });

  useEffect(() => {
    if (!live) return;
    const ops = useOperationsStore.getState();
    ops.startLiveUpdates();
    void ops.loadFromServer();
    const review = useReviewStore.getState();
    review.startPolling();
    return () => {
      ops.stopLiveUpdates();
      review.stopPolling();
    };
  }, [live]);

  return (
    <>
      <ServerShutdown watch={live} />
      <KeyboardShortcutsDialog
        open={helpOpen}
        onClose={() => setHelpOpen(false)}
        shortcuts={SEARCH_AND_HELP_SHORTCUTS}
      />
    </>
  );
}

/**
 * The books module's app-wide providers under the platform shell, in main.tsx's
 * order: ABO's AuthProvider (its pages still read useAuth from contexts/), its
 * toasts (they carry an Undo action the shell's toasts do not), the operation
 * tracker, and the URL-state flush. The shell mounts them inside its router,
 * above every route, the sign-in pages included.
 *
 * ABO's AuthProvider reads the session once, when it mounts, and the shell's
 * own sign-in page is what logs the user in or out now. So it is keyed on the
 * shell's session: a sign-in, a sign-out or a different user remounts it, and
 * it reads the new session. While the shell is still loading it stays mounted.
 */
export function BooksAppProviders({ children }: { children: ReactNode }) {
  const shell = useShellAuth();
  const sessionKey = shell.status === 'authenticated' ? `user:${shell.user?.id ?? ''}` : shell.status === 'loading' ? 'loading' : 'anonymous';
  return (
    <FlushOnNavigate>
      <AuthProvider key={sessionKey}>
        <ToastProvider>
          <OperationTrackerProvider>
            <BooksSession />
            {children}
          </OperationTrackerProvider>
        </ToastProvider>
      </AuthProvider>
    </FlushOnNavigate>
  );
}
