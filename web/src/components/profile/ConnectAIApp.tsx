// file: web/src/components/profile/ConnectAIApp.tsx
// guid: 2405277d-ca61-4d28-8afd-37016c45e971

import { useState } from 'react';
import { Alert, Box, Button, MenuItem, Stack, TextField, Typography } from '@mui/material';
import { createAPIKey, type CreateAPIKeyResponse } from '../../services/api';
import type { AIAccess } from '../../services/aiAccess';
import { aiKeyChoices } from '../../utils/apiKeyScopes';
import { CopyButton } from '../common/CopyButton';

const KEY_DAYS = 365;

/** The command that adds the library to Claude Code, for every folder. */
function connectCommand(address: string, headers: readonly string[]): string {
  return [
    `claude mcp add --scope user --transport http audiobooks ${address}`,
    ...headers.map((h) => `--header "${h}"`),
  ].join(' ');
}

/** Makes a key for an AI app and shows the command that uses it, once. */
export function ConnectAIApp({ access, onKeyMade }: { access: AIAccess; onKeyMade?: () => void }) {
  const choices = aiKeyChoices(access.groups.map((g) => g.id));
  const [picked, setPicked] = useState(0);
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState('');
  const [made, setMade] = useState<CreateAPIKeyResponse | null>(null);
  const choice = choices[picked] ?? choices[0];

  const make = async () => {
    setBusy(true);
    setFailure('');
    try {
      const day = new Date().toLocaleDateString('en-CA');
      setMade(
        await createAPIKey({
          name: `${choice.label}, ${day}`,
          scopes: [...choice.scopes],
          expires_in_days: KEY_DAYS,
          kind: 'ai',
        })
      );
      onKeyMade?.();
    } catch (err) {
      setFailure(err instanceof Error ? err.message : 'Failed to create the key');
    } finally {
      setBusy(false);
    }
  };

  if (!choice) return null;
  const command =
    made &&
    connectCommand(`${window.location.origin}${access.path}`, [
      `Authorization: Bearer ${made.token}`,
    ]);
  const off = access.groups.some((g) => choice.groups.includes(g.id) && !g.on);

  return (
    <Stack spacing={1.5}>
      <Typography variant="subtitle2" component="h3">
        Connect Claude Code
      </Typography>
      {access.behind_sign_in ? (
        <Alert severity="info">
          This address has a sign-in page in front of it, and an AI app cannot get past that with a
          key. Open this page at the address you use at home to connect one.
        </Alert>
      ) : (
        <>
          <Typography variant="body2">
            Choose what the app may do. The button makes a key for it and gives you one command to
            run.
          </Typography>
          <Stack direction="row" spacing={1} useFlexGap sx={{ flexWrap: 'wrap' }}>
            <TextField
              select
              size="small"
              label="The app may"
              value={choices.indexOf(choice)}
              onChange={(e) => setPicked(Number(e.target.value))}
              sx={{ minWidth: 260 }}
            >
              {choices.map((c, i) => (
                <MenuItem key={c.label} value={i}>
                  {c.does}
                </MenuItem>
              ))}
            </TextField>
            <Button variant="contained" disabled={busy} onClick={() => void make()}>
              {made ? 'Make another key' : 'Make the command'}
            </Button>
          </Stack>
          {off && (
            <Typography variant="body2" color="text.secondary">
              Some of this is switched off above. The app can do it once you switch it on.
            </Typography>
          )}
          {failure && <Alert severity="error">{failure}</Alert>}
          {made && command && (
            <Stack spacing={1}>
              <Alert severity="warning">
                Copy this now: the key in it is shown only once. Anyone who has it can act as you.
              </Alert>
              <Box
                component="pre"
                tabIndex={0}
                sx={{ m: 0, p: 1.5, borderRadius: 1, bgcolor: 'action.hover', overflowX: 'auto' }}
              >
                <code>{command}</code>
              </Box>
              <Box sx={{ ml: -1 }}>
                <CopyButton label="Copy the command" value={command} />
              </Box>
              <Typography variant="body2" color="text.secondary">
                Run it in a terminal, then ask Claude "who am I in my audiobook library?".
                {made.expires_at &&
                  ` The key works until ${new Date(made.expires_at).toLocaleDateString()}.`}{' '}
                You can revoke it under API Keys below.
              </Typography>
            </Stack>
          )}
          <Typography variant="body2" color="text.secondary">
            Other apps that take a server address and a key work the same way.
          </Typography>
        </>
      )}
    </Stack>
  );
}
