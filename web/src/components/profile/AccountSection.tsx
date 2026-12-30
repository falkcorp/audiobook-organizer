// file: web/src/components/profile/AccountSection.tsx
// guid: 7a4c9e20-3d7b-4a1f-8b5c-6e2f1d0a9b75

import { useState, type FormEvent } from 'react';
import { Alert, Box, Button, Stack, TextField, Typography } from '@mui/material';
import { useAuth as useShellAuth } from '@mediacore/shell';
import {
  changePassword,
  listMySignIns,
  updateMe,
  type MyAccount,
} from '../../services/coreIdentity';
import { LoadError } from './LoadError';
import { ProfileSection } from './ProfileSection';
import { useLoaded } from './useLoaded';

type Outcome = { ok: boolean; text: string } | null;

function OutcomeAlert({ outcome }: { outcome: Outcome }) {
  return outcome && <Alert severity={outcome.ok ? 'success' : 'error'}>{outcome.text}</Alert>;
}

const failed = (err: unknown): Outcome => ({
  ok: false,
  text: err instanceof Error ? err.message : 'That did not work',
});

function EmailForm({ email, onSaved }: { email: string; onSaved: () => void }) {
  const auth = useShellAuth();
  const [value, setValue] = useState(email);
  const [saving, setSaving] = useState(false);
  const [outcome, setOutcome] = useState<Outcome>(null);
  const next = value.trim();

  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (saving || !next || next === email) return;
    setSaving(true);
    setOutcome(null);
    try {
      await updateMe({ email: next });
      setOutcome({ ok: true, text: 'Email saved.' });
      onSaved();
      await auth.refresh();
    } catch (err) {
      setOutcome(failed(err));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Stack component="form" onSubmit={(e) => void save(e)} spacing={2}>
      <Stack direction="row" spacing={1} sx={{ alignItems: 'flex-start' }}>
        <TextField
          label="Email"
          type="email"
          size="small"
          fullWidth
          value={value}
          onChange={(e) => setValue(e.target.value)}
        />
        <Button type="submit" variant="outlined" disabled={saving || !next || next === email}>
          Save
        </Button>
      </Stack>
      <OutcomeAlert outcome={outcome} />
    </Stack>
  );
}

function PasswordForm({ onChanged }: { onChanged: () => void }) {
  const [current, setCurrent] = useState('');
  const [next, setNext] = useState('');
  const [again, setAgain] = useState('');
  const [saving, setSaving] = useState(false);
  const [outcome, setOutcome] = useState<Outcome>(null);

  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (saving) return;
    if (next !== again) {
      setOutcome({ ok: false, text: 'The new passwords do not match.' });
      return;
    }
    setSaving(true);
    setOutcome(null);
    try {
      await changePassword({ current_password: current, new_password: next });
      setCurrent('');
      setNext('');
      setAgain('');
      setOutcome({ ok: true, text: 'Password changed. Your other sessions are signed out.' });
      onChanged();
    } catch (err) {
      setOutcome(failed(err));
    } finally {
      setSaving(false);
    }
  };

  const field = (label: string, value: string, set: (v: string) => void, autoComplete: string) => (
    <TextField
      label={label}
      type="password"
      size="small"
      value={value}
      onChange={(e) => set(e.target.value)}
      autoComplete={autoComplete}
    />
  );
  return (
    <Stack component="form" onSubmit={(e) => void save(e)} spacing={2}>
      <Typography variant="subtitle2">Change password</Typography>
      {field('Current password', current, setCurrent, 'current-password')}
      {field('New password', next, setNext, 'new-password')}
      {field('New password again', again, setAgain, 'new-password')}
      <OutcomeAlert outcome={outcome} />
      <Box>
        <Button type="submit" variant="outlined" disabled={saving || !current || !next || !again}>
          Change password
        </Button>
      </Box>
    </Stack>
  );
}

const PROVIDERS: Record<string, string> = {
  cfaccess: 'Cloudflare Access',
  google: 'Google',
  github: 'GitHub',
};

function SignInMethods({ account }: { account: MyAccount }) {
  const { data, error, reload } = useLoaded(listMySignIns);
  return (
    <Box>
      <Typography variant="subtitle2" gutterBottom>
        Ways to sign in
      </Typography>
      {error && <LoadError message={error} onRetry={reload} />}
      <Box component="ul" sx={{ m: 0, pl: 2 }}>
        <Typography component="li" variant="body2">
          {account.has_password
            ? 'Password, with your username or email'
            : 'No password on this account. An admin can send you a link to set one.'}
        </Typography>
        {data?.signIns.map((s) => (
          <Typography
            component="li"
            variant="body2"
            key={`${s.provider} ${s.subject} ${s.linked_at}`}
          >
            {PROVIDERS[s.provider] ?? s.provider}
            {s.email ? ` · ${s.email}` : ''} · linked {new Date(s.linked_at).toLocaleDateString()}
          </Typography>
        ))}
      </Box>
      {!!data?.unreadable && (
        <Alert severity="warning" sx={{ mt: 1 }}>
          {data.unreadable} linked sign-in(s) could not be read.
        </Alert>
      )}
    </Box>
  );
}

export function AccountSection({
  account,
  onSaved,
  onPasswordChanged,
}: {
  account: MyAccount;
  onSaved: () => void;
  onPasswordChanged: () => void;
}) {
  return (
    <ProfileSection title="Sign-in">
      <Stack spacing={3} sx={{ maxWidth: 480 }}>
        <EmailForm email={account.email} onSaved={onSaved} />
        <SignInMethods account={account} />
        {account.has_password && <PasswordForm onChanged={onPasswordChanged} />}
      </Stack>
    </ProfileSection>
  );
}
