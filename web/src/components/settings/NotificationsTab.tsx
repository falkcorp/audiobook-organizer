// file: web/src/components/settings/NotificationsTab.tsx
// guid: 1e912477-e811-432c-bec4-b6489bccc1c6

// Notifications since the F7-09 flip: the notify integration instances
// (/api/core/v1/integrations/notify/instances), which replace HEAD's plugin list
// (/api/v1/plugins, deleted with internal/plugin, ruling R9). A webhook is a
// core.webhook instance (webhook-<n>), the mail sender the core.email instance.
// Secrets (the webhook signing secret and bearer token, the SMTP password) are
// write-only: a typed value is stored with the instance PUT, a blank field keeps
// the stored one, Clear removes it. There is no per-instance test: core has no
// notify test probe.

import { useCallback, useEffect, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Chip,
  CircularProgress,
  FormControlLabel,
  IconButton,
  Paper,
  Stack,
  Switch,
  TextField,
  Typography,
} from '@mui/material';
import { Refresh as RefreshIcon } from '@mui/icons-material';
import {
  createInstance,
  deleteInstance,
  listInstances,
  putInstance,
  type IntegrationInstance,
  type InstanceChange,
} from '../../services/coreIntegrations';
import { describeRequestError } from '../../utils/apiResponse';
import { useSignInRequiredForAction } from '../../hooks/useSignInRequiredForAction';

const WEBHOOK = 'core.webhook';
const EMAIL = 'core.email';
const LOAD_TIMEOUT_MS = 30_000;

/** The plain settings fields the form edits, by adapter. */
const PLAIN_FIELDS: Record<
  string,
  { field: string; label: string; list?: boolean; number?: boolean }[]
> = {
  [WEBHOOK]: [
    { field: 'url', label: 'URL' },
    { field: 'method', label: 'Method (POST or PUT)' },
  ],
  [EMAIL]: [
    { field: 'host', label: 'SMTP host' },
    { field: 'port', label: 'SMTP port', number: true },
    { field: 'username', label: 'SMTP username' },
    { field: 'from', label: 'From' },
    { field: 'to', label: 'To (comma separated)', list: true },
  ],
};

/** The write-only secret fields, by adapter. */
const SECRET_FIELDS: Record<string, { field: string; label: string }[]> = {
  [WEBHOOK]: [
    { field: 'secret', label: 'Signing secret' },
    { field: 'token', label: 'Bearer token' },
  ],
  [EMAIL]: [{ field: 'password', label: 'SMTP password' }],
};

function asText(v: unknown, list?: boolean): string {
  if (list && Array.isArray(v)) return v.join(', ');
  if (v === undefined || v === null) return '';
  return String(v);
}

/** The next free webhook-<n> id. */
export function nextWebhookId(existing: readonly IntegrationInstance[]): string {
  const used = new Set(existing.map((i) => i.id));
  let n = 1;
  while (used.has(`webhook-${n}`)) n++;
  return `webhook-${n}`;
}

function NotifyInstanceCard({
  inst,
  onSaved,
  onDeleted,
}: {
  inst: IntegrationInstance;
  onSaved: (next: IntegrationInstance) => void;
  onDeleted: (id: string) => void;
}) {
  const plain = PLAIN_FIELDS[inst.adapter] ?? [];
  const secretFields = SECRET_FIELDS[inst.adapter] ?? [];
  const settings = (inst.settings ?? {}) as Record<string, unknown>;
  const initial = () =>
    Object.fromEntries(plain.map((f) => [f.field, asText(settings[f.field], f.list)]));
  const [draft, setDraft] = useState<Record<string, string>>(initial);
  const [secrets, setSecrets] = useState<Record<string, string>>({});
  const [clears, setClears] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const gate = useSignInRequiredForAction();

  useEffect(() => {
    setDraft(initial());
    setSecrets({});
    setClears([]);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [inst]);

  const run = async (change: InstanceChange, base: IntegrationInstance = inst) => {
    setBusy(true);
    setError('');
    try {
      onSaved(await putInstance(base, change));
    } catch (e: unknown) {
      if (!gate.refuse(e))
        setError(describeRequestError(e, `Failed to save: ${(e as Error).message}`));
    } finally {
      setBusy(false);
    }
  };

  const save = () => {
    const next: Record<string, unknown> = { ...settings };
    for (const f of plain) {
      const raw = (draft[f.field] ?? '').trim();
      if (raw === '') delete next[f.field];
      else if (f.list)
        next[f.field] = raw
          .split(',')
          .map((s) => s.trim())
          .filter(Boolean);
      else if (f.number) next[f.field] = Number(raw);
      else next[f.field] = raw;
    }
    void run({ secrets, clearSecrets: clears }, { ...inst, settings: next });
  };

  const remove = async () => {
    if (!window.confirm(`Delete ${inst.name || inst.id}? Its secrets are deleted too.`)) return;
    setBusy(true);
    setError('');
    try {
      await deleteInstance(inst.kind, inst.id);
      onDeleted(inst.id);
    } catch (e: unknown) {
      if (!gate.refuse(e))
        setError(describeRequestError(e, `Failed to delete: ${(e as Error).message}`));
      setBusy(false);
    }
  };

  return (
    <Paper variant="outlined" sx={{ p: 2 }} data-testid={`notify-${inst.id}`}>
      <Stack direction="row" spacing={1} sx={{ alignItems: 'center', mb: 1, flexWrap: 'wrap' }}>
        <Typography variant="subtitle1" sx={{ flex: 1 }}>
          {inst.name || inst.id}
        </Typography>
        <Chip
          size="small"
          label={
            inst.adapter === EMAIL ? 'E-mail' : inst.adapter === WEBHOOK ? 'Webhook' : inst.adapter
          }
        />
        <FormControlLabel
          control={
            <Switch
              checked={inst.enabled}
              disabled={busy || gate.blocked}
              onChange={(e) => void run({ enabled: e.target.checked })}
              slotProps={{ input: { 'aria-label': `Enable ${inst.name || inst.id}` } }}
            />
          }
          label="Enabled"
        />
      </Stack>
      {gate.notice && <Box sx={{ mb: 2 }}>{gate.notice}</Box>}
      {error && (
        <Alert severity="error" sx={{ mb: 2 }}>
          {error}
        </Alert>
      )}
      <Stack spacing={1.5}>
        {plain.map((f) => (
          <TextField
            key={f.field}
            size="small"
            label={f.label}
            value={draft[f.field] ?? ''}
            disabled={busy || !!inst.locked?.[f.field]}
            helperText={inst.locked?.[f.field] ? `Locked: ${inst.locked[f.field]}` : undefined}
            onChange={(e) => setDraft((prev) => ({ ...prev, [f.field]: e.target.value }))}
          />
        ))}
        {secretFields.map((f) => {
          const saved = !!inst.secrets_set?.[f.field];
          const clearing = clears.includes(f.field);
          return (
            <Stack key={f.field} direction="row" spacing={1} sx={{ alignItems: 'center' }}>
              <TextField
                size="small"
                type="password"
                autoComplete="new-password"
                label={f.label}
                value={secrets[f.field] ?? ''}
                disabled={busy || clearing}
                placeholder={saved ? 'Saved; type to replace' : ''}
                helperText={clearing ? 'Cleared on save' : saved ? 'A value is saved' : 'Not set'}
                onChange={(e) => setSecrets((prev) => ({ ...prev, [f.field]: e.target.value }))}
                sx={{ flex: 1 }}
              />
              {saved && (
                <Button
                  size="small"
                  color={clearing ? 'inherit' : 'error'}
                  onClick={() =>
                    setClears((prev) =>
                      clearing ? prev.filter((c) => c !== f.field) : [...prev, f.field]
                    )
                  }
                >
                  {clearing ? 'Keep' : 'Clear'}
                </Button>
              )}
            </Stack>
          );
        })}
        <Stack direction="row" spacing={1}>
          <Button size="small" variant="contained" disabled={busy || gate.blocked} onClick={save}>
            Save
          </Button>
          <Button
            size="small"
            color="error"
            disabled={busy || gate.blocked}
            onClick={() => void remove()}
          >
            Delete
          </Button>
        </Stack>
      </Stack>
    </Paper>
  );
}

export default function NotificationsTab() {
  const [instances, setInstances] = useState<IntegrationInstance[] | null>(null);
  const [error, setError] = useState('');
  const [creating, setCreating] = useState(false);
  const [newUrl, setNewUrl] = useState('');
  const gate = useSignInRequiredForAction();

  const load = useCallback(async (signal?: AbortSignal) => {
    setInstances(null);
    setError('');
    try {
      const list = await listInstances('notify', { signal });
      if (!signal?.aborted) setInstances(list);
    } catch (e: unknown) {
      if (signal?.aborted) return;
      setError(describeRequestError(e, `Failed to load notifications: ${(e as Error).message}`));
      setInstances([]);
    }
  }, []);

  useEffect(() => {
    const ctl = new AbortController();
    const timer = setTimeout(() => ctl.abort(), LOAD_TIMEOUT_MS);
    void load(ctl.signal).finally(() => clearTimeout(timer));
    return () => {
      clearTimeout(timer);
      ctl.abort();
    };
  }, [load]);

  const addWebhook = async () => {
    setCreating(true);
    setError('');
    try {
      const id = nextWebhookId(instances ?? []);
      const created = await createInstance('notify', {
        id,
        adapter: WEBHOOK,
        name: `Webhook ${id.slice('webhook-'.length)}`,
        enabled: false,
        priority: 0,
        local: false,
        settings: { url: newUrl.trim() },
      });
      setInstances((prev) => [...(prev ?? []), created]);
      setNewUrl('');
    } catch (e: unknown) {
      if (!gate.refuse(e))
        setError(describeRequestError(e, `Failed to add a webhook: ${(e as Error).message}`));
    } finally {
      setCreating(false);
    }
  };

  return (
    <Box>
      <Stack direction="row" sx={{ alignItems: 'center', justifyContent: 'space-between', mb: 2 }}>
        <Typography variant="h6">Notifications</Typography>
        <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
          <TextField
            size="small"
            label="New webhook URL"
            value={newUrl}
            onChange={(e) => setNewUrl(e.target.value)}
          />
          <Button
            size="small"
            variant="outlined"
            disabled={creating || instances === null || gate.blocked || newUrl.trim() === ''}
            onClick={() => void addWebhook()}
          >
            Add webhook
          </Button>
          <IconButton onClick={() => void load()} disabled={instances === null} title="Refresh">
            <RefreshIcon />
          </IconButton>
        </Stack>
      </Stack>
      <Typography variant="body2" sx={{ color: 'text.secondary', mb: 2 }}>
        Webhooks and the e-mail sender that receive the library&apos;s event notifications. A new
        webhook starts disabled: add its secret if the receiver checks one, then enable it.
      </Typography>
      {gate.notice && <Box sx={{ mb: 2 }}>{gate.notice}</Box>}
      {error && (
        <Alert severity="error" sx={{ mb: 2 }} data-testid="notify-error">
          {error}
        </Alert>
      )}
      {instances === null ? (
        <Box sx={{ display: 'flex', justifyContent: 'center', py: 4 }}>
          <CircularProgress data-testid="notify-loading" />
        </Box>
      ) : instances.length === 0 ? (
        error ? null : (
          <Alert severity="info" data-testid="notify-empty">
            No notification targets are configured.
          </Alert>
        )
      ) : (
        <Stack spacing={2}>
          {instances.map((inst) => (
            <NotifyInstanceCard
              key={inst.id}
              inst={inst}
              onSaved={(next) =>
                setInstances((prev) => (prev ?? []).map((i) => (i.id === next.id ? next : i)))
              }
              onDeleted={(id) => setInstances((prev) => (prev ?? []).filter((i) => i.id !== id))}
            />
          ))}
        </Stack>
      )}
    </Box>
  );
}
