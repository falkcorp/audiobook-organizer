// file: web/src/App.tsx
// guid: 3c4d5e6f-7a8b-9c0d-1e2f-3a4b5c6d7e8f
import { useState, useEffect, useCallback, lazy, Suspense, useRef } from 'react';
import { STORAGE_KEYS } from './lib/storageKeys';
import { Routes, Route, Navigate, useLocation } from 'react-router';
import { Box, Backdrop, CircularProgress, Typography, Stack } from '@mui/material';
import { MainLayout } from './components/layout/MainLayout';
import { WelcomeWizard } from './components/wizard/WelcomeWizard';
import { booksSetup } from './modules/books/pages/booksSetup';
import { KeyboardShortcutsDialog } from './components/KeyboardShortcutsDialog';
import { ErrorBoundary } from './components/ErrorBoundary';
import { StaleBuildBanner } from './components/StaleBuildBanner';
import { Dashboard } from './pages/Dashboard';
import { Login } from './pages/Login';
import { AcceptInvite } from './pages/AcceptInvite';
import { TempLogin } from './pages/TempLogin';
import { NotFound } from './pages/NotFound';
import { ABS_REDIRECTS } from './utils/absRedirects';
import { isMobilePath } from './mobile/paths';
import { useServerShutdown } from './services/coreEvents';
import { useAuth } from './contexts/AuthContext';
import { useOperationsStore } from './stores/useOperationsStore';
import { useReviewStore } from './stores/useReviewStore';
import { useKeyboardShortcuts } from './hooks/useKeyboardShortcuts';
import { apiFetch, isAuthRedirectError } from './utils/apiFetch';
import { pagePaths, LEGACY_DEDUP_PATHS } from './lib/pagePaths';

// Lazy-loaded pages (code-split for smaller initial bundle)
const Library = lazy(() => import('./pages/Library').then((m) => ({ default: m.Library })));
const BookDetail = lazy(() =>
  import('./pages/BookDetail').then((m) => ({ default: m.BookDetail }))
);
const Works = lazy(() => import('./pages/Works').then((m) => ({ default: m.Works })));
const System = lazy(() => import('./pages/System').then((m) => ({ default: m.System })));
const Settings = lazy(() => import('./pages/Settings').then((m) => ({ default: m.Settings })));
const FileBrowser = lazy(() =>
  import('./pages/FileBrowser').then((m) => ({ default: m.FileBrowser }))
);
// The old /dedup surfaces are redirects into /review now.
const DedupRedirect = lazy(() => import('./pages/DedupRedirect'));

// A redirect that keeps the incoming query string, for a legacy path whose links
// carry parameters the target page still reads.
function RedirectKeepingSearch({ to }: { to: string }) {
  const { search } = useLocation();
  return <Navigate to={{ pathname: to, search }} replace />;
}
const Series = lazy(() => import('./pages/Series').then((m) => ({ default: m.Series })));
const Authors = lazy(() => import('./pages/Authors').then((m) => ({ default: m.Authors })));
const Diagnostics = lazy(() =>
  import('./pages/Diagnostics').then((m) => ({ default: m.Diagnostics }))
);
const ActivityLog = lazy(() => import('./pages/ActivityLog'));
const Playlists = lazy(() => import('./pages/Playlists'));
const PlaylistDetail = lazy(() => import('./pages/PlaylistDetail'));
const Collections = lazy(() => import('./pages/Collections'));
const CollectionDetail = lazy(() => import('./pages/CollectionDetail'));
const AuthorDetail = lazy(() => import('./pages/AuthorDetail'));
const Setup = lazy(() => import('./pages/Setup'));
const Users = lazy(() => import('./pages/Users'));
const TrashedVersions = lazy(() => import('./pages/TrashedVersions'));
// /review is the unified workspace: dedup, metadata apply and the review queue
// in three lanes on one screen. No `review_show_legacy` toggle -- one user, no
// migration window, so a compatibility gate would be pure cost with nobody to
// protect. Phase 7 deleted the surfaces it replaced (ReviewQueue,
// MetadataReviewDialog, UnifiedDedupTab); git is the safety net now.
const ReviewWorkspace = lazy(() =>
  import('./components/review/ReviewWorkspace').then((m) => ({ default: m.ReviewWorkspace }))
);
// The phone-first admin PWA (docs/plans/2026-12-06-mobile-admin-pwa.md). Its own
// chunk, rendered outside MainLayout.
const MobileApp = lazy(() => import('./mobile/MobileApp'));

/**
 * Tells App when the server announces it is going down (core.stream.closed.v1 with
 * reason "shutdown"). It is a component, not a hook call in App, because it must mount
 * only once a session exists: it holds the shared stream open, and the stream is
 * authenticated, so on the login page it would be refused in a loop. It renders nothing.
 */
function ServerShutdownWatcher({ onShutdown }: { onShutdown: () => void }) {
  useServerShutdown(onShutdown);
  return null;
}

function App() {
  const auth = useAuth();
  const location = useLocation();
  const [showWizard, setShowWizard] = useState(false);
  const [wizardCheckComplete, setWizardCheckComplete] = useState(false);
  const [serverShutdown, setServerShutdown] = useState(false);
  const [reconnectAttempts, setReconnectAttempts] = useState(0);
  const [shortcutsOpen, setShortcutsOpen] = useState(false);

  const handleShowShortcuts = useCallback(() => setShortcutsOpen(true), []);
  const handleServerShutdown = useCallback(() => setServerShutdown(true), []);
  useKeyboardShortcuts({ onShowHelp: handleShowShortcuts });

  useEffect(() => {
    if (!auth.initialized) {
      return;
    }
    if (auth.requiresAuth && !auth.isAuthenticated) {
      setShowWizard(false);
      setWizardCheckComplete(true);
      return;
    }

    let cancelled = false;
    const checkWizardStatus = async () => {
      try {
        const setupRequired = await booksSetup.isRequired();
        if (!cancelled) {
          setShowWizard(setupRequired);
          if (!setupRequired) {
            localStorage.setItem(STORAGE_KEYS.WELCOME_WIZARD_COMPLETED, 'true');
          }
        }
      } catch (_error) {
        const wizardCompleted = localStorage.getItem(STORAGE_KEYS.WELCOME_WIZARD_COMPLETED);
        if (!cancelled) {
          setShowWizard(!wizardCompleted);
        }
      } finally {
        if (!cancelled) {
          setWizardCheckComplete(true);
        }
      }
    };

    checkWizardStatus();

    return () => {
      cancelled = true;
    };
  }, [auth.initialized, auth.isAuthenticated, auth.requiresAuth]);

  // Load recent ops and keep polling the task timeline once the user is
  // authenticated (no event stream until F6). This keeps the bell populated
  // across page reloads and current while runs move.
  useEffect(() => {
    if (!auth.initialized || (auth.requiresAuth && !auth.isAuthenticated)) return;
    const store = useOperationsStore.getState();
    store.startLiveUpdates();
    void store.loadFromServer();
    return () => store.stopLiveUpdates();
  }, [auth.initialized, auth.isAuthenticated, auth.requiresAuth]);

  // Poll the review-queue count once the user is authenticated so the banner +
  // sidebar badge stay live. The interval lifecycle lives in the store (guarded
  // against double-start), mirroring the ops SSE effect above.
  useEffect(() => {
    if (!auth.initialized || (auth.requiresAuth && !auth.isAuthenticated)) return;
    const review = useReviewStore.getState();
    review.startPolling();
    return () => review.stopPolling();
  }, [auth.initialized, auth.isAuthenticated, auth.requiresAuth]);

  // Reconnect attempts when server is down
  const intervalRef = useRef<ReturnType<typeof setInterval> | null>(null);
  const isUnmountedRef = useRef(false);

  useEffect(() => {
    return () => {
      isUnmountedRef.current = true;
      if (intervalRef.current) clearInterval(intervalRef.current);
    };
  }, []);

  useEffect(() => {
    if (!serverShutdown) return;

    if (intervalRef.current) clearInterval(intervalRef.current);
    intervalRef.current = setInterval(async () => {
      if (isUnmountedRef.current) return;
      try {
        const response = await apiFetch('/health');
        if (response.ok) {
          // Server is back, reload the page
          window.location.reload();
        }
      } catch (e) {
        if (isAuthRedirectError(e)) {
          // The server is up, but the Cloudflare Access session expired while
          // it was restarting, so every request is bounced to the login page.
          // Counting this as "still down" would strand the user behind the
          // reconnect overlay forever; a full reload hands the browser to the
          // identity provider's sign-in page.
          window.location.reload();
          return;
        }
        // Server still down, increment attempts
        if (!isUnmountedRef.current) {
          setReconnectAttempts((prev) => prev + 1);
        }
      }
    }, 5000); // Try every 5 seconds

    return () => {
      if (intervalRef.current) clearInterval(intervalRef.current);
    };
  }, [serverShutdown]);

  const handleWizardComplete = () => {
    setShowWizard(false);
    // Force a full reload so dashboard fetches fresh data after setup
    window.location.reload();
  };

  // The invitation page is public and stands alone: an invitee has no session
  // yet, and a signed-in user opening someone's link should see the same page,
  // not the app shell. It must render before the auth/wizard gates below.
  // Both links carry their one-time token in the URL fragment (/invite#token=...,
  // /login/temp#token=...), never the path or query (07 section 7.4.3): the old
  // /invite/:token form is not routed.
  if (location.pathname === pagePaths.invite || location.pathname === pagePaths.tempLogin) {
    return (
      <Routes>
        <Route path={pagePaths.invite} element={<AcceptInvite />} />
        <Route path={pagePaths.tempLogin} element={<TempLogin />} />
      </Routes>
    );
  }

  if (!auth.initialized || !wizardCheckComplete) {
    return null;
  }

  const requiresLogin = auth.requiresAuth && !auth.isAuthenticated;

  return (
    <Box sx={{ display: 'flex', height: '100vh', overflow: 'hidden' }}>
      {/* Offers a reload when apiFetch sees a response from a newer build. Fixed
          position, so it sits over the login page and the app alike. */}
      <StaleBuildBanner />

      {/* The backdrop below waits for the server's shutdown frame. Once it has come the
          watcher is unmounted, which lets go of the stream (the overlay's poll takes over). */}
      {!requiresLogin && !serverShutdown && <ServerShutdownWatcher onShutdown={handleServerShutdown} />}

      {/* Shutdown/Restart Overlay */}
      <Backdrop
        open={serverShutdown}
        sx={(theme) => ({
          color: '#fff',
          zIndex: theme.zIndex.drawer + 9999,
        })}
      >
        <Stack
          spacing={3}
          sx={{
            alignItems: 'center',
          }}
        >
          <CircularProgress color="inherit" size={60} />
          <Typography variant="h5">Server Shutting Down</Typography>
          <Typography variant="body1" sx={{ opacity: 0.8 }}>
            Attempting to reconnect...
          </Typography>
          {reconnectAttempts > 0 && (
            <Typography variant="caption" sx={{ opacity: 0.6 }}>
              Attempt {reconnectAttempts}
            </Typography>
          )}
        </Stack>
      </Backdrop>

      {!requiresLogin && <WelcomeWizard open={showWizard} onComplete={handleWizardComplete} />}

      {requiresLogin ? (
        <Routes>
          <Route path={pagePaths.login} element={<Login />} />
          <Route
            path="*"
            element={
              <Navigate
                to={pagePaths.login}
                replace
                // Only /m carries its path through login, so the installed
                // home-screen app returns to itself. The desktop redirect is
                // unchanged.
                state={
                  isMobilePath(location.pathname)
                    ? { from: location.pathname + location.search }
                    : undefined
                }
              />
            }
          />
        </Routes>
      ) : isMobilePath(location.pathname) ? (
        <Suspense fallback={<CircularProgress sx={{ m: 4 }} />}>
          <Routes>
            <Route
              path="/m/*"
              element={
                <ErrorBoundary>
                  <MobileApp />
                </ErrorBoundary>
              }
            />
          </Routes>
        </Suspense>
      ) : (
        <MainLayout>
          <Suspense fallback={<CircularProgress sx={{ m: 4 }} />}>
            <Routes>
              <Route path="/" element={<Navigate to={pagePaths.dashboard} replace />} />
              <Route
                path={pagePaths.dashboard}
                element={
                  <ErrorBoundary>
                    <Dashboard />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.library}
                element={
                  <ErrorBoundary>
                    <Library defaultPreset="standard" />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.fingerprints}
                element={
                  <ErrorBoundary>
                    <Library defaultPreset="fingerprints" />
                  </ErrorBoundary>
                }
              />
              <Route
                path={`${pagePaths.library}/:id`}
                element={
                  <ErrorBoundary>
                    <BookDetail />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.works}
                element={
                  <ErrorBoundary>
                    <Works />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.system}
                element={
                  <ErrorBoundary>
                    <System />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.settings}
                element={
                  <ErrorBoundary>
                    <Settings />
                  </ErrorBoundary>
                }
              />
              <Route path={pagePaths.login} element={<Navigate to={pagePaths.dashboard} replace />} />
              <Route
                path={pagePaths.files}
                element={
                  <ErrorBoundary>
                    <FileBrowser />
                  </ErrorBoundary>
                }
              />
              {/* /operations carries its query across: /operations?op=<id> is a link
                  to one operation. /maintenance was a Maintenance tab before the
                  System page grew tabs, so it lands on that tab. */}
              <Route path={pagePaths.operations} element={<RedirectKeepingSearch to={pagePaths.activity} />} />
              <Route
                path="/maintenance"
                element={<Navigate to={`${pagePaths.system}?tab=maintenance`} replace />}
              />
              {/* One redirect element for all four legacy dedup paths: it maps
                  ?tab= to a Review lane and keeps ?book= and ?band=. */}
              {LEGACY_DEDUP_PATHS.map((path) => (
                <Route
                  key={path}
                  path={path}
                  element={
                    <ErrorBoundary>
                      <DedupRedirect />
                    </ErrorBoundary>
                  }
                />
              ))}
              <Route
                path={pagePaths.series}
                element={
                  <ErrorBoundary>
                    <Series />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.authors}
                element={
                  <ErrorBoundary>
                    <Authors />
                  </ErrorBoundary>
                }
              />
              {/* Declared after /authors/dedup (a static redirect) — gin-style
                  ranking applies in react-router too: a static segment beats the
                  :id wildcard, so the redirect keeps working. */}
              <Route
                path={`${pagePaths.authors}/:id`}
                element={
                  <ErrorBoundary>
                    <AuthorDetail />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.diagnostics}
                element={
                  <ErrorBoundary>
                    <Diagnostics />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.activity}
                element={
                  <ErrorBoundary>
                    <ActivityLog />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.playlists}
                element={
                  <ErrorBoundary>
                    <Playlists />
                  </ErrorBoundary>
                }
              />
              <Route
                path={`${pagePaths.playlists}/:id`}
                element={
                  <ErrorBoundary>
                    <PlaylistDetail />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.collections}
                element={
                  <ErrorBoundary>
                    <Collections />
                  </ErrorBoundary>
                }
              />
              <Route
                path={`${pagePaths.collections}/:id`}
                element={
                  <ErrorBoundary>
                    <CollectionDetail />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.setup}
                element={
                  <ErrorBoundary>
                    <Setup />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.users}
                element={
                  <ErrorBoundary>
                    <Users />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.versions}
                element={
                  <ErrorBoundary>
                    <TrashedVersions />
                  </ErrorBoundary>
                }
              />
              <Route
                path={pagePaths.review}
                element={
                  <ErrorBoundary>
                    <ReviewWorkspace />
                  </ErrorBoundary>
                }
              />
              {ABS_REDIRECTS.map(({ from, to }) => (
                <Route key={from} path={from} element={<Navigate to={to} replace />} />
              ))}
              <Route path="*" element={<NotFound />} />
            </Routes>
          </Suspense>
        </MainLayout>
      )}
      <KeyboardShortcutsDialog open={shortcutsOpen} onClose={() => setShortcutsOpen(false)} />
    </Box>
  );
}

export default App;
