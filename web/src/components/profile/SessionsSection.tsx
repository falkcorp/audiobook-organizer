// file: web/src/components/profile/SessionsSection.tsx
// guid: e2b8d6f1-4c9a-4d73-a0f5-1a7c3e5b8d96

import { useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Chip,
  CircularProgress,
  Divider,
  Stack,
  Typography,
} from '@mui/material';
import { listMySessions, revokeMySession, type MySession } from '../../services/coreIdentity';
import { LoadError } from './LoadError';
import { ProfileSection } from './ProfileSection';
import { useLoaded } from './useLoaded';

const BROWSERS: [RegExp, string][] = [
  [/Edg\//, 'Edge'],
  [/OPR\//, 'Opera'],
  [/Firefox\/|FxiOS\//, 'Firefox'],
  [/Chrome\/|CriOS\//, 'Chrome'],
  [/Safari\//, 'Safari'],
];
const SYSTEMS: [RegExp, string][] = [
  [/iPhone/, 'iPhone'],
  [/iPad/, 'iPad'],
  [/Android/, 'Android'],
  [/Mac OS X|Macintosh/, 'Mac'],
  [/Windows/, 'Windows'],
  [/Linux/, 'Linux'],
];

function deviceName(userAgent: string | undefined): string {
  if (!userAgent) return 'Unknown device';
  const find = (list: [RegExp, string][]) => list.find(([re]) => re.test(userAgent))?.[1];
  const browser = find(BROWSERS);
  const system = find(SYSTEMS);
  if (browser && system) return `${browser} on ${system}`;
  return browser ?? system ?? userAgent.slice(0, 60);
}

const ORIGINS: Record<string, string> = {
  'delegated:temp_login': 'one-time link',
  'delegated:invite': 'invitation',
};

export function SessionsSection({ method }: { method: string }) {
  const { data, error, reload } = useLoaded(listMySessions);
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState('');
  const others = data?.filter((s) => !s.current) ?? [];

  const signOut = async (sessions: MySession[]) => {
    setBusy(true);
    setFailure('');
    const results = await Promise.allSettled(sessions.map((s) => revokeMySession(s.public_id)));
    const bad = results.find((r) => r.status === 'rejected');
    if (bad) setFailure(bad.reason instanceof Error ? bad.reason.message : 'Failed to sign out');
    reload();
    setBusy(false);
  };

  return (
    <ProfileSection
      title="Active sessions"
      action={
        others.length > 1 && (
          <Button size="small" color="error" disabled={busy} onClick={() => void signOut(others)}>
            Sign out all others
          </Button>
        )
      }
    >
      <Stack spacing={2}>
        {failure && <Alert severity="error">{failure}</Alert>}
        {error && <LoadError message={error} onRetry={reload} />}
        {method === 'ext:cfaccess' && (
          <Alert severity="info">
            This browser is signed in through Cloudflare Access, which keeps its own sessions. They
            are not in this list.
          </Alert>
        )}
        {!data && !error && <CircularProgress size={24} aria-label="Loading sessions" />}
        {data?.length === 0 && <Typography color="text.secondary">No open sessions.</Typography>}
        <Stack
          component="ul"
          divider={<Divider component="li" aria-hidden />}
          spacing={1}
          sx={{ m: 0, p: 0, listStyle: 'none' }}
        >
          {data?.map((s) => (
            <Stack
              component="li"
              key={s.public_id}
              direction="row"
              spacing={2}
              sx={{ alignItems: 'center', justifyContent: 'space-between' }}
            >
              <Box sx={{ minWidth: 0 }}>
                <Typography variant="body2" component="div" title={s.user_agent}>
                  {deviceName(s.user_agent)}{' '}
                  {s.current && (
                    <Chip size="small" color="success" label="This browser" sx={{ ml: 1 }} />
                  )}
                </Typography>
                <Typography variant="caption" color="text.secondary">
                  {[
                    `Last used ${new Date(s.last_seen).toLocaleString()}`,
                    s.client_addr,
                    ORIGINS[s.origin] && `signed in with a ${ORIGINS[s.origin]}`,
                  ]
                    .filter(Boolean)
                    .join(' · ')}
                </Typography>
              </Box>
              {!s.current && (
                <Button
                  size="small"
                  disabled={busy}
                  onClick={() => void signOut([s])}
                  aria-label={`Sign out ${deviceName(s.user_agent)}`}
                >
                  Sign out
                </Button>
              )}
            </Stack>
          ))}
        </Stack>
      </Stack>
    </ProfileSection>
  );
}
