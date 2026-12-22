// file: web/src/components/feedback/FeedbackWaitingBanner.tsx
// guid: 309b7d48-3652-4b7a-bcfa-7ff0b03fe0fc

import { useEffect, useState } from 'react';
import { Alert, Box } from '@mui/material';
import { CORE_PERMISSIONS } from '../../generated/permissions';
import { useHasPermission } from '../../hooks/useLibraryPermission';
import { getFeedbackStatus, type FeedbackStatus } from '../../services/feedbackApi';

const POLL_MS = 10 * 60 * 1000;
/** A report normally leaves within seconds; one waiting this long is stuck. */
const STUCK_MS = 15 * 60 * 1000;

/**
 * Tells the owner on every page that people's feedback is stuck on the server
 * and why (delivery not set up, a token that expired), since nobody else can
 * see that and the senders were told it was received. It goes away once the
 * reports are filed. A failed read keeps the last answer.
 */
export function FeedbackWaitingBanner() {
  const isOwner = useHasPermission(CORE_PERMISSIONS.USERS_MANAGE);
  const [stuck, setStuck] = useState<FeedbackStatus | null>(null);

  useEffect(() => {
    if (!isOwner) return;
    let stopped = false;
    const check = async () => {
      try {
        const s = await getFeedbackStatus();
        const since = s.oldest_waiting ? Date.now() - Date.parse(s.oldest_waiting) : 0;
        if (!stopped) setStuck(s.waiting > 0 && since > STUCK_MS ? s : null);
      } catch {
        // Keep the last answer until the next poll.
      }
    };
    void check();
    const timer = setInterval(() => void check(), POLL_MS);
    return () => {
      stopped = true;
      clearInterval(timer);
    };
  }, [isOwner]);

  if (!isOwner || !stuck) return null;
  const n = stuck.waiting;
  return (
    <Box sx={{ mb: 2 }}>
      <Alert severity="warning">
        {n === 1 ? '1 feedback report is' : `${n} feedback reports are`} waiting on this server and could not be filed
        {stuck.last_error ? `: ${stuck.last_error}` : ''}.
      </Alert>
    </Box>
  );
}
