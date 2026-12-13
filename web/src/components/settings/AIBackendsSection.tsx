// file: web/src/components/settings/AIBackendsSection.tsx
// guid: 9e1f2a3b-4c5d-6e7f-8a9b-0c1d2e3f4a5b

// AI backends since the F7-09 flip: each backend is an ai integration instance
// (/api/core/v1/integrations/ai/instances). HEAD's ai_backend modes
// (embedding_mode, llm_mode, local_base_url, local_*_model) were folded into
// those instances by the cutover and are no settings any more, so this section
// edits the instances themselves: enabled, URL and the text/embedding models,
// each saved with the instance's own PUT. The connection check reports every
// enabled local OpenAI-compatible instance (GET /api/v1/ai/backends/status).

import { useCallback, useEffect, useState } from 'react';
import {
  Box,
  Typography,
  TextField,
  Grid,
  Button,
  Alert,
  Chip,
  Stack,
  CircularProgress,
  Dialog,
  DialogTitle,
  DialogContent,
  DialogContentText,
  DialogActions,
  Paper,
  Switch,
  FormControlLabel,
} from '@mui/material';
import * as api from '../../services/api';
import {
  listInstances,
  putInstance,
  type IntegrationInstance,
} from '../../services/coreIntegrations';

/** The settings fields this section edits on an ai instance. */
const EDITED = ['url', 'text_model', 'embed_model'] as const;
type Edited = (typeof EDITED)[number];
type Draft = Record<Edited, string>;

const LOAD_TIMEOUT_MS = 30_000;

function draftOf(inst: IntegrationInstance): Draft {
  const s = (inst.settings ?? {}) as Record<string, unknown>;
  const str = (k: string) => (typeof s[k] === 'string' ? (s[k] as string) : '');
  return { url: str('url'), text_model: str('text_model'), embed_model: str('embed_model') };
}

/** The changed fields of draft against inst, as settings; an emptied field is removed. */
function changedSettings(inst: IntegrationInstance, draft: Draft): Record<string, unknown> | null {
  const before = draftOf(inst);
  const out: Record<string, unknown> = {};
  for (const k of EDITED) {
    if (draft[k].trim() !== before[k])
      out[k] = draft[k].trim() === '' ? undefined : draft[k].trim();
  }
  return Object.keys(out).length > 0 ? out : null;
}

export function AIBackendsSection() {
  const [instances, setInstances] = useState<IntegrationInstance[] | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [drafts, setDrafts] = useState<Record<string, Draft>>({});
  const [savingId, setSavingId] = useState<string | null>(null);
  const [saveError, setSaveError] = useState<string | null>(null);

  const [status, setStatus] = useState<api.AIBackendsStatus | null>(null);
  const [testing, setTesting] = useState(false);
  const [testError, setTestError] = useState<string | null>(null);
  const [pullTarget, setPullTarget] = useState<string | null>(null);
  const [pulling, setPulling] = useState(false);
  const [pullError, setPullError] = useState<string | null>(null);

  const load = useCallback(async (signal?: AbortSignal) => {
    setLoadError(null);
    try {
      const list = await listInstances('ai', { signal });
      if (signal?.aborted) return;
      setInstances(list);
      setDrafts(Object.fromEntries(list.map((i) => [i.id, draftOf(i)])));
    } catch (e) {
      if (signal?.aborted) return;
      setLoadError(e instanceof Error ? e.message : 'Failed to load the AI backends');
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

  const replace = (next: IntegrationInstance) => {
    setInstances((prev) => (prev ?? []).map((i) => (i.id === next.id ? next : i)));
    setDrafts((prev) => ({ ...prev, [next.id]: draftOf(next) }));
  };

  const save = async (inst: IntegrationInstance, change: Parameters<typeof putInstance>[1]) => {
    setSavingId(inst.id);
    setSaveError(null);
    try {
      replace(await putInstance(inst, change));
    } catch (e) {
      setSaveError(`${inst.name || inst.id}: ${e instanceof Error ? e.message : 'save failed'}`);
    } finally {
      setSavingId(null);
    }
  };

  const saveDraft = (inst: IntegrationInstance) => {
    const changed = changedSettings(inst, drafts[inst.id] ?? draftOf(inst));
    if (!changed) return;
    // An emptied field is dropped from the settings, not sent as "".
    const settings: Record<string, unknown> = { ...(inst.settings ?? {}) };
    for (const [k, v] of Object.entries(changed)) {
      if (v === undefined) delete settings[k];
      else settings[k] = v;
    }
    void save({ ...inst, settings }, {});
  };

  const runStatusCheck = async () => {
    setTesting(true);
    setTestError(null);
    try {
      setStatus(await api.getAIBackendsStatus());
    } catch (e: unknown) {
      setTestError((e as Error).message);
    } finally {
      setTesting(false);
    }
  };

  const handlePullConfirm = async () => {
    if (!pullTarget) return;
    setPulling(true);
    setPullError(null);
    try {
      await api.pullAIBackendModel(pullTarget);
      setPullTarget(null);
      setStatus(await api.getAIBackendsStatus());
    } catch (e: unknown) {
      setPullError((e as Error).message);
    } finally {
      setPulling(false);
    }
  };

  return (
    <Box>
      <Typography variant="h6" gutterBottom>
        AI Backends
      </Typography>
      <Typography variant="body2" sx={{ color: 'text.secondary', mb: 2 }}>
        Each AI backend is an integration instance. Enable the ones that should serve requests; the
        router picks among the enabled backends that offer what a request needs.
      </Typography>

      {loadError && (
        <Alert severity="error" sx={{ mb: 2 }} data-testid="ai-backends-load-error">
          {loadError}
        </Alert>
      )}
      {saveError && (
        <Alert severity="error" sx={{ mb: 2 }} onClose={() => setSaveError(null)}>
          {saveError}
        </Alert>
      )}

      {instances === null ? (
        <CircularProgress size={24} data-testid="ai-backends-loading" />
      ) : instances.length === 0 && !loadError ? (
        <Typography
          variant="body2"
          sx={{ color: 'text.secondary' }}
          data-testid="ai-backends-empty"
        >
          No AI backends are configured.
        </Typography>
      ) : (
        <Stack spacing={2}>
          {instances.map((inst) => {
            const draft = drafts[inst.id] ?? draftOf(inst);
            const dirty = changedSettings(inst, draft) !== null;
            const busy = savingId === inst.id;
            const keySet = inst.secrets_set?.api_key;
            return (
              <Paper
                key={inst.id}
                variant="outlined"
                sx={{ p: 2 }}
                data-testid={`ai-backend-${inst.id}`}
              >
                <Stack
                  direction="row"
                  spacing={1}
                  sx={{ alignItems: 'center', mb: 1, flexWrap: 'wrap' }}
                >
                  <Typography variant="subtitle1" sx={{ flex: 1 }}>
                    {inst.name || inst.id}
                  </Typography>
                  <Chip size="small" label={inst.local ? 'Local' : 'Cloud'} />
                  {keySet !== undefined && (
                    <Chip
                      size="small"
                      label={keySet ? 'API key set' : 'No API key'}
                      color={keySet ? 'success' : 'default'}
                    />
                  )}
                  <FormControlLabel
                    control={
                      <Switch
                        checked={inst.enabled}
                        disabled={busy}
                        onChange={(e) => void save(inst, { enabled: e.target.checked })}
                        slotProps={{ input: { 'aria-label': `Enable ${inst.name || inst.id}` } }}
                      />
                    }
                    label="Enabled"
                  />
                </Stack>
                <Grid container spacing={2}>
                  {EDITED.map((field) => (
                    <Grid key={field} size={{ xs: 12, sm: 4 }}>
                      <TextField
                        fullWidth
                        size="small"
                        label={
                          field === 'url'
                            ? 'Base URL'
                            : field === 'text_model'
                              ? 'LLM model'
                              : 'Embedding model'
                        }
                        value={draft[field]}
                        disabled={busy || !!inst.locked?.[field]}
                        helperText={
                          inst.locked?.[field] ? `Locked: ${inst.locked[field]}` : undefined
                        }
                        onChange={(e) =>
                          setDrafts((prev) => ({
                            ...prev,
                            [inst.id]: { ...draft, [field]: e.target.value },
                          }))
                        }
                      />
                    </Grid>
                  ))}
                </Grid>
                <Button
                  size="small"
                  variant="outlined"
                  sx={{ mt: 1 }}
                  disabled={!dirty || busy}
                  onClick={() => saveDraft(inst)}
                >
                  {busy ? 'Saving…' : 'Save'}
                </Button>
              </Paper>
            );
          })}
        </Stack>
      )}

      <Box sx={{ mt: 2 }}>
        <Button
          variant="outlined"
          size="small"
          onClick={runStatusCheck}
          disabled={testing}
          startIcon={testing ? <CircularProgress size={14} /> : undefined}
        >
          {testing ? 'Testing…' : 'Test Connection'}
        </Button>
      </Box>

      {testError && (
        <Alert severity="error" sx={{ mt: 2 }}>
          {testError}
        </Alert>
      )}

      {status && (
        <Stack spacing={1} sx={{ mt: 2 }} data-testid="ai-backends-status">
          {status.backends.length === 0 && (
            <Alert severity="info">No enabled local backend to check.</Alert>
          )}
          {status.backends.map((b) => {
            const models = [b.embedding_model, b.llm_model].filter(
              (m): m is api.AIBackendModelStatus => !!m
            );
            return (
              <Paper key={b.ref} variant="outlined" sx={{ p: 1.5 }}>
                <Stack direction="row" spacing={1} sx={{ alignItems: 'center', flexWrap: 'wrap' }}>
                  <Typography variant="body2" sx={{ fontWeight: 'medium' }}>
                    {b.name || b.ref}
                  </Typography>
                  <Typography variant="caption" sx={{ color: 'text.secondary' }}>
                    {b.url}
                  </Typography>
                  <Chip
                    size="small"
                    label={b.reachable ? 'Reachable' : 'Unreachable'}
                    color={b.reachable ? 'success' : 'default'}
                  />
                </Stack>
                {b.error && (
                  <Alert severity="warning" sx={{ mt: 1 }}>
                    {b.error}
                  </Alert>
                )}
                {models.map((m) => (
                  <Stack
                    key={m.name}
                    direction="row"
                    spacing={1}
                    sx={{ alignItems: 'center', mt: 1 }}
                  >
                    <Typography variant="body2">{m.name}</Typography>
                    <Chip
                      size="small"
                      label={m.pulled ? 'Pulled' : 'Not pulled'}
                      color={m.pulled ? 'success' : 'warning'}
                    />
                    {!m.pulled && (
                      <Button size="small" onClick={() => setPullTarget(m.name)}>
                        Pull now
                      </Button>
                    )}
                  </Stack>
                ))}
                {b.reachable && models.length > 0 && models.every((m) => m.pulled) && (
                  <Alert severity="success" sx={{ mt: 1 }}>
                    All configured models are pulled.
                  </Alert>
                )}
              </Paper>
            );
          })}
        </Stack>
      )}

      <Dialog open={!!pullTarget} onClose={() => (pulling ? undefined : setPullTarget(null))}>
        <DialogTitle>Pull model?</DialogTitle>
        <DialogContent>
          <DialogContentText>
            {pullTarget ? `${pullTarget} not pulled — Pull now?` : ''}
          </DialogContentText>
          {pullError && (
            <Alert severity="error" sx={{ mt: 2 }}>
              {pullError}
            </Alert>
          )}
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setPullTarget(null)} disabled={pulling}>
            Cancel
          </Button>
          <Button
            onClick={handlePullConfirm}
            variant="contained"
            disabled={pulling}
            startIcon={pulling ? <CircularProgress size={14} /> : undefined}
          >
            {pulling ? 'Installing…' : 'Confirm'}
          </Button>
        </DialogActions>
      </Dialog>
    </Box>
  );
}
