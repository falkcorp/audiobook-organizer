// file: web/src/pages/Profile.tsx
// guid: 94d2c7ab-1e6f-4f08-b3a9-0c5d8e7f2a61

import { useState } from 'react';
import { Avatar, Box, Paper, Stack, Typography } from '@mui/material';
import { APIKeysTab } from '../components/settings/APIKeysTab';
import { SignInRequiredNotice } from '../components/common/SignInRequiredNotice';
import { AIAccessSection } from '../components/profile/AIAccessSection';
import { AccountSection } from '../components/profile/AccountSection';
import { ListeningSection } from '../components/profile/ListeningSection';
import { LoadError } from '../components/profile/LoadError';
import { SessionsSection } from '../components/profile/SessionsSection';
import { useLoaded } from '../components/profile/useLoaded';
import { useAuth } from '../contexts/AuthContext';
import { getMyAccount } from '../services/coreIdentity';
import { isAuthOff } from '../utils/signInRequired';

/** The sections about the account itself: they need a signed-in person. */
function AccountSections() {
  const { data: account, error, reload } = useLoaded(getMyAccount);
  // Bumped when the password changes, which signs the other sessions out.
  const [sessionsKey, setSessionsKey] = useState(0);
  // Bumped when a key is made for an AI app, so the list below shows it.
  const [keysKey, setKeysKey] = useState(0);
  if (error) return <LoadError message={error} onRetry={reload} />;
  if (!account) return null;
  return (
    <>
      <AccountSection
        account={account}
        onSaved={reload}
        onPasswordChanged={() => setSessionsKey((k) => k + 1)}
      />
      <SessionsSection key={sessionsKey} method={account.method} />
      <AIAccessSection onKeyMade={() => setKeysKey((k) => k + 1)} />
      <Paper
        component="section"
        aria-label="API keys"
        variant="outlined"
        sx={{ p: { xs: 2, sm: 3 }, minWidth: 0 }}
      >
        <APIKeysTab key={keysKey} />
      </Paper>
    </>
  );
}

/** Everything about the signed-in person, opened from the account menu. */
export default function Profile() {
  const { user, authEnabled, initialized } = useAuth();
  const name = user?.username ?? 'Your profile';
  return (
    <Box sx={{ maxWidth: 1100, mx: 'auto', p: { xs: 1, sm: 3 } }}>
      <Stack direction="row" spacing={2} sx={{ alignItems: 'center', mb: 3 }}>
        <Avatar
          sx={{ width: 56, height: 56, bgcolor: 'primary.dark', color: 'primary.contrastText' }}
        >
          {name.slice(0, 2).toUpperCase()}
        </Avatar>
        <Box sx={{ minWidth: 0 }}>
          <Typography variant="h4" component="h1" noWrap>
            {name}
          </Typography>
          {user && (
            <Typography variant="body2" color="text.secondary" noWrap>
              {[
                user.email,
                user.roles?.join(', '),
                user.created_at && `joined ${new Date(user.created_at).toLocaleDateString()}`,
              ]
                .filter(Boolean)
                .join(' · ')}
            </Typography>
          )}
        </Box>
      </Stack>
      <Stack spacing={3}>
        <ListeningSection />
        {isAuthOff(authEnabled, initialized) ? <SignInRequiredNotice /> : <AccountSections />}
      </Stack>
    </Box>
  );
}
