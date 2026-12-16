// file: web/src/components/ServerShutdown.tsx
// guid: 669502f2-afd2-4a52-87d8-6217164a7fe3
import { useCallback, useEffect, useRef, useState } from 'react';
import { Backdrop, CircularProgress, Stack, Typography } from '@mui/material';
import { useServerShutdown } from '../services/coreEvents';
import { apiFetch, isAuthRedirectError } from '../utils/apiFetch';

/**
 * Tells ServerShutdown when the server announces it is going down (core.stream.closed.v1
 * with reason "shutdown"). It is a component, not a hook call, because it must mount
 * only once a session exists: it holds the shared stream open, and the stream is
 * authenticated, so on the login page it would be refused in a loop. It renders nothing.
 */
function ServerShutdownWatcher({ onShutdown }: { onShutdown: () => void }) {
  useServerShutdown(onShutdown);
  return null;
}

/** How often the overlay polls /health while the server is down. */
export const RECONNECT_INTERVAL_MS = 5000;

/**
 * The "Server Shutting Down" overlay: watches the event stream while `watch` is
 * true (a signed-in session), then covers the page and polls /health every five
 * seconds, reloading once the server answers. Mounted by App today and by the
 * books module's providers under the platform shell.
 */
export function ServerShutdown({ watch }: { watch: boolean }) {
  const [down, setDown] = useState(false);
  const [attempts, setAttempts] = useState(0);
  const onShutdown = useCallback(() => setDown(true), []);
  const unmounted = useRef(false);

  useEffect(() => {
    unmounted.current = false;
    return () => {
      unmounted.current = true;
    };
  }, []);

  useEffect(() => {
    if (!down) return;
    const timer = setInterval(async () => {
      if (unmounted.current) return;
      try {
        const response = await apiFetch('/health');
        if (response.ok) window.location.reload();
      } catch (e) {
        if (isAuthRedirectError(e)) {
          // The server is up, but the Cloudflare Access session expired while
          // it was restarting, so every request is bounced to the login page.
          // Counting this as "still down" would strand the user behind the
          // overlay forever; a full reload hands the browser to the identity
          // provider's sign-in page.
          window.location.reload();
          return;
        }
        if (!unmounted.current) setAttempts((n) => n + 1);
      }
    }, RECONNECT_INTERVAL_MS);
    return () => clearInterval(timer);
  }, [down]);

  return (
    <>
      {/* Once the shutdown frame has come the watcher is unmounted, which lets go of
          the stream (the overlay's poll takes over). */}
      {watch && !down && <ServerShutdownWatcher onShutdown={onShutdown} />}
      <Backdrop open={down} sx={(theme) => ({ color: '#fff', zIndex: theme.zIndex.drawer + 9999 })}>
        <Stack spacing={3} sx={{ alignItems: 'center' }}>
          <CircularProgress color="inherit" size={60} />
          <Typography variant="h5">Server Shutting Down</Typography>
          <Typography variant="body1" sx={{ opacity: 0.8 }}>
            Attempting to reconnect...
          </Typography>
          {attempts > 0 && (
            <Typography variant="caption" sx={{ opacity: 0.6 }}>
              Attempt {attempts}
            </Typography>
          )}
        </Stack>
      </Backdrop>
    </>
  );
}
