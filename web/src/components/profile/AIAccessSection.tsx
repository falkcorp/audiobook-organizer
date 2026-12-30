// file: web/src/components/profile/AIAccessSection.tsx
// guid: a85bb4f9-ae9f-4a50-ac5a-2b99cb942c2a

import { useState } from 'react';
import {
  Alert,
  Box,
  CircularProgress,
  FormControlLabel,
  Stack,
  Switch,
  Typography,
} from '@mui/material';
import { getAIAccess, setAIAccess, type AIAccess } from '../../services/aiAccess';
import { LoadError } from './LoadError';
import { ProfileSection } from './ProfileSection';
import { useLoaded } from './useLoaded';

const GROUPS: Record<string, [label: string, detail: string]> = {
  read: ['Look things up', 'Find books, and see your reading history and playlists.'],
  mine: ['Mark books for me', 'Mark books as read, unread or abandoned.'],
  playlists: ['Change my playlists', 'Make playlists and dynamic playlists, and edit yours.'],
  edits: ['Edit book details', 'Change titles, authors and other details everyone sees.'],
  imports: ['Import books', 'Bring new books into the library.'],
};

function Code({ children }: { children: string }) {
  return (
    <Box
      component="pre"
      tabIndex={0}
      sx={{ m: 0, p: 1.5, borderRadius: 1, bgcolor: 'action.hover', overflowX: 'auto' }}
    >
      <code>{children}</code>
    </Box>
  );
}

/** The person's own switches for AI apps, and how to connect one. */
export function AIAccessSection() {
  const { data, error, reload } = useLoaded(getAIAccess);
  const [saved, setSaved] = useState<AIAccess | null>(null);
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState('');
  const access = saved ?? data;
  const address = access ? `${window.location.origin}${access.path}` : '';

  const change = async (id: string, on: boolean) => {
    setBusy(true);
    setFailure('');
    try {
      setSaved(await setAIAccess({ [id]: on }));
    } catch (err) {
      setFailure(err instanceof Error ? err.message : 'Failed to save');
    } finally {
      setBusy(false);
    }
  };

  return (
    <ProfileSection title="What AI apps may do for me">
      <Stack spacing={2}>
        {error && <LoadError message={error} onRetry={reload} />}
        {failure && <Alert severity="error">{failure}</Alert>}
        {!access && !error && <CircularProgress size={24} aria-label="Loading AI access" />}
        {access && (
          <>
            {!access.enabled && (
              <Alert severity="info">
                This server does not let AI apps connect yet. Your choices here apply once it does.
              </Alert>
            )}
            {access.unreadable && (
              <Alert severity="warning">
                Your earlier choices could not be read, so everything is off. Turn on what you want.
              </Alert>
            )}
            <Typography variant="body2" color="text.secondary">
              An AI app you connect acts as you. It can only do what is switched on here.
            </Typography>
            <Stack spacing={1}>
              {access.groups.map(({ id, on }) => {
                const [label, detail] = GROUPS[id] ?? [id, ''];
                return (
                  <FormControlLabel
                    key={id}
                    sx={{ alignItems: 'flex-start' }}
                    control={
                      <Switch
                        checked={on}
                        disabled={busy}
                        onChange={(e) => void change(id, e.target.checked)}
                        slotProps={{ input: { 'aria-label': label } }}
                      />
                    }
                    label={
                      <Box sx={{ pt: 0.75 }}>
                        <Typography variant="body2">{label}</Typography>
                        <Typography variant="caption" color="text.secondary">
                          {detail}
                        </Typography>
                      </Box>
                    }
                  />
                );
              })}
            </Stack>
            {access.enabled && (
              <Stack spacing={1}>
                <Typography variant="subtitle2" component="h3">
                  Connect Claude Code
                </Typography>
                <Typography variant="body2">
                  Create an API key below, starting from one of the AI choices. Then run this with
                  your key in place of YOUR_KEY:
                </Typography>
                <Code>
                  {`claude mcp add --transport http audiobooks ${address} --header "Authorization: Bearer YOUR_KEY"`}
                </Code>
                <Typography variant="body2" color="text.secondary">
                  Other apps that take a server address and a key work the same way.
                </Typography>
              </Stack>
            )}
          </>
        )}
      </Stack>
    </ProfileSection>
  );
}
