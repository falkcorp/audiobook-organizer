// file: web/src/modules/books/invite/PhoneKeyOnAccept.tsx
// guid: 11a76447-cb2e-4436-85d6-54ff2c9c55ea

// The guest's one-time phone-app key on the shell's invite page (F4-08 B10s contract). The shell's
// InvitePage shows a module's inviteAccepted component once core's accept has succeeded and the
// session is open; this one POSTs /api/v1/auth/phone-key/claim once (same origin, with the session
// cookie, no body, no query) and shows the key once. The key lives in component state only and is
// gone when the page goes. A link-only invite (404) or any failure shows nothing.

import { useEffect, useRef, useState } from 'react';
import { Alert, Box, Button, Typography } from '@mui/material';
import type { InviteAcceptedProps } from '@mediacore/shell';
import type { PhoneAppKey } from '../../../services/coreIdentity';
import { claimPhoneKey } from '../../../services/phoneKeyClaim';

/** A copy button that never touches storage; a refused clipboard just leaves the label alone. */
function CopyButton({ label, value }: { label: string; value: string }) {
  const [copied, setCopied] = useState(false);
  return (
    <Button
      size="small"
      variant="outlined"
      sx={{ ml: 1 }}
      aria-label={label}
      onClick={() => {
        navigator.clipboard
          ?.writeText(value)
          .then(() => setCopied(true))
          .catch(() => undefined);
      }}
    >
      {copied ? 'Copied' : 'Copy'}
    </Button>
  );
}

export function PhoneAppKeyPanel({ phoneApp }: { phoneApp: PhoneAppKey }) {
  if (phoneApp.status !== 'issued') {
    return (
      <Alert severity="warning">
        {phoneApp.message || 'Your phone-app key could not be created.'} Ask the administrator to
        reissue your phone-app key.
      </Alert>
    );
  }
  const idHeader = phoneApp.id_header || 'CF-Access-Client-Id';
  const secretHeader = phoneApp.secret_header || 'CF-Access-Client-Secret';
  return (
    <Box>
      <Alert severity="warning">
        This is your own phone-app key. It is shown <strong>only once</strong> and will not be shown
        again: copy it now. If you lose it, ask the administrator to reissue it.
      </Alert>
      <Typography variant="h6" sx={{ mt: 2 }}>
        Phone app
      </Typography>
      <Box component="ol" sx={{ pl: 3, '& li': { mb: 1 } }}>
        <li>
          In your Audiobookshelf-compatible app, add this server and open its custom headers
          setting.
        </li>
        <li>
          Add the header <code>{idHeader}</code> with the value
          <br />
          <code data-testid="phone-app-client-id">{phoneApp.client_id}</code>
          <CopyButton label="Copy client ID" value={phoneApp.client_id ?? ''} />
        </li>
        <li>
          Add the header <code>{secretHeader}</code> with the value
          <br />
          <code data-testid="phone-app-client-secret">{phoneApp.client_secret}</code>
          <CopyButton label="Copy client secret" value={phoneApp.client_secret ?? ''} />
        </li>
        <li>
          Sign in with your username and the password you just chose. Do not share these values:
          they are for you alone and can be revoked at any time.
        </li>
      </Box>
    </Box>
  );
}

/** books' inviteAccepted: claims the phone-app key once and holds Continue until the claim settles. */
export function PhoneKeyOnAccept({ holdContinue }: InviteAcceptedProps) {
  const [phoneApp, setPhoneApp] = useState<PhoneAppKey | null>(null);
  // The claim is a one-shot: a ref, not state, so a re-render or a re-run effect cannot start another.
  const claimStarted = useRef(false);
  const mounted = useRef(false);

  useEffect(() => {
    mounted.current = true;
    if (!claimStarted.current) {
      claimStarted.current = true;
      holdContinue(true);
      void claimPhoneKey().then((claimed) => {
        if (!mounted.current) return;
        if (claimed) setPhoneApp(claimed);
        holdContinue(false);
      });
    }
    return () => {
      mounted.current = false;
    };
    // holdContinue is a fresh closure per shell render; the claim must run once per mount.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  return phoneApp ? <PhoneAppKeyPanel phoneApp={phoneApp} /> : null;
}
