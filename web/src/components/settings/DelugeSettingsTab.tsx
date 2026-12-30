// file: web/src/components/settings/DelugeSettingsTab.tsx
// guid: 4f2a3b1c-5d6e-4a70-b8c5-3d7e0f1b9a99

import { useCallback, useEffect, useState } from 'react';
import { Link as RouterLink } from 'react-router';
import {
  Alert,
  Box,
  Button,
  Chip,
  Divider,
  Grid,
  Paper,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  TextField,
  Typography,
} from '@mui/material';
import { apiFetch } from '../../utils/apiFetch';
import { importDialogPath } from '../../lib/pagePaths';
import { describeRequestError, responseErrorMessage, unwrapData } from '@mediacore/api-client';
import { describeLock } from '@mediacore/api-client';
import {
  createInstance,
  getInstance,
  putInstance,
  type IntegrationInstance,
} from '../../services/coreIntegrations';

const API_BASE = '/api/v1';

// Calls a Deluge endpoint and returns the unwrapped payload. A non-2xx answer
// throws with the server's reason (or `HTTP <status>`), and an expired session
// throws ApiAuthRedirectError from apiFetch, so neither can be mistaken for data.
async function delugeRequest<T>(path: string, init?: RequestInit): Promise<T> {
  const resp = await apiFetch(`${API_BASE}${path}`, init);
  if (!resp.ok) throw new Error(await responseErrorMessage(resp));
  return unwrapData<T>(await resp.json());
}

interface DelugeStatus {
  configured: boolean;
  url: string;
}

interface TorrentInfo {
  hash: string;
  name: string;
  save_path: string;
  /** The torrent's file or folder as this server sees it; save_path is Deluge's view. */
  content_path?: string;
  state: string;
  progress: number;
}

// The Deluge settings GET /api/v1/config still serves that the server can lock,
// in display order. A value in the server's config file or a DELUGE_* environment
// variable beats the saved one on every start, so the tab names which are locked
// and by what. The password is listed by name only; its value never reaches the
// browser. Since the F7-09 flip the Web URL and password belong to the
// download/deluge integration instance (its `locked` map says what pins them).
const DELUGE_SETTINGS: { key: string; label: string }[] = [
  { key: 'deluge_web_password', label: 'Web password' },
  { key: 'deluge_discovery_label', label: 'Discovery label' },
  { key: 'deluge_discovery_enabled', label: 'Discovery enabled' },
  { key: 'deluge_move_enabled', label: 'Move storage enabled' },
];

interface DelugeSettingsTabProps {
  /** Config keys the server is forcing (`env_locked` from GET /api/v1/config). */
  envLocked?: string[];
  /** The same keys mapped to what locks each (`setting_locks`): variable, flag or config file. */
  settingLocks?: Record<string, string>;
}

export default function DelugeSettingsTab({
  envLocked = [],
  settingLocks = {},
}: DelugeSettingsTabProps) {
  const lockedSettings = DELUGE_SETTINGS.filter((s) => envLocked.includes(s.key));
  // The download/deluge instance: undefined while loading, null when none exists.
  const [instance, setInstance] = useState<IntegrationInstance | null | undefined>(undefined);
  const [instanceError, setInstanceError] = useState('');
  const [urlDraft, setUrlDraft] = useState('');
  const [passwordDraft, setPasswordDraft] = useState('');
  const [saving, setSaving] = useState(false);
  const [saveNotice, setSaveNotice] = useState('');
  const urlLock = instance?.locked?.url;
  const passwordLock = instance?.locked?.password;
  const [status, setStatus] = useState<DelugeStatus | null>(null);
  const [testResult, setTestResult] = useState<{ connected: boolean; error?: string } | null>(null);
  const [testing, setTesting] = useState(false);
  const [requestError, setRequestError] = useState('');
  const [torrents, setTorrents] = useState<Record<string, TorrentInfo>>({});
  const [showTorrents, setShowTorrents] = useState(false);
  const [importing, setImporting] = useState(false);
  const [importResult, setImportResult] = useState<{
    total: number;
    imported: number;
    failed: number;
  } | null>(null);

  const loadStatus = useCallback(() => {
    delugeRequest<DelugeStatus>('/deluge/status')
      .then(setStatus)
      .catch((err) => setRequestError(describeRequestError(err, 'Failed to load Deluge status')));
  }, []);

  useEffect(() => {
    loadStatus();
  }, [loadStatus]);

  useEffect(() => {
    const ctl = new AbortController();
    getInstance('download', 'deluge', { signal: ctl.signal })
      .then((inst) => {
        if (ctl.signal.aborted) return;
        setInstance(inst);
        const url = (inst?.settings as Record<string, unknown> | undefined)?.url;
        setUrlDraft(typeof url === 'string' ? url : '');
      })
      .catch((err) => {
        if (ctl.signal.aborted) return;
        setInstance(null);
        setInstanceError(describeRequestError(err, 'Failed to load the Deluge integration'));
      });
    return () => ctl.abort();
  }, []);

  const savedUrl = (() => {
    const url = (instance?.settings as Record<string, unknown> | undefined)?.url;
    return typeof url === 'string' ? url : '';
  })();
  const dirty = urlDraft.trim() !== savedUrl || passwordDraft !== '';

  // The Web URL and password are the download/deluge instance's url and
  // password: written with the instance's PUT (a POST when there is none yet),
  // never PUT /api/v1/config, which refuses the password (R12).
  const handleSave = useCallback(async () => {
    setSaving(true);
    setInstanceError('');
    setSaveNotice('');
    try {
      const url = urlDraft.trim();
      const secrets = passwordDraft ? { password: passwordDraft } : undefined;
      const next = instance
        ? await putInstance(instance, { settings: { url }, secrets })
        : await createInstance('download', {
            id: 'deluge',
            adapter: 'core.deluge',
            name: 'Deluge',
            enabled: true,
            priority: 0,
            local: false,
            settings: { url },
            secrets,
          });
      setInstance(next);
      setPasswordDraft('');
      setSaveNotice('Deluge connection saved.');
      loadStatus();
    } catch (err) {
      setInstanceError(
        describeRequestError(err, `Failed to save the Deluge connection: ${(err as Error).message}`)
      );
    } finally {
      setSaving(false);
    }
  }, [instance, urlDraft, passwordDraft, loadStatus]);

  const handleTestConnection = useCallback(async () => {
    setTesting(true);
    setTestResult(null);
    setRequestError('');
    try {
      const data = await delugeRequest<{ connected: boolean }>('/deluge/test-connection', {
        method: 'POST',
      });
      setTestResult(data);
    } catch (err: unknown) {
      setTestResult({ connected: false, error: describeRequestError(err, (err as Error).message) });
    } finally {
      setTesting(false);
    }
  }, []);

  const handleLoadTorrents = useCallback(async () => {
    setRequestError('');
    try {
      const data = await delugeRequest<{ torrents?: Record<string, TorrentInfo> }>(
        '/deluge/torrents'
      );
      setTorrents(data.torrents || {});
      setShowTorrents(true);
    } catch (err) {
      setTorrents({});
      setShowTorrents(false);
      setRequestError(
        describeRequestError(err, `Failed to load torrents: ${(err as Error).message}`)
      );
    }
  }, []);

  const handleBulkImport = useCallback(async () => {
    setImporting(true);
    setImportResult(null);
    setRequestError('');
    try {
      const data = await delugeRequest<{ total: number; imported: number; failed: number }>(
        '/discovery/import',
        { method: 'POST', body: JSON.stringify({ dry_run: false }) }
      );
      setImportResult({ total: data.total, imported: data.imported, failed: data.failed });
    } catch (err) {
      setRequestError(describeRequestError(err, `Import failed: ${(err as Error).message}`));
    } finally {
      setImporting(false);
    }
  }, []);

  return (
    <Box>
      <Typography variant="h6" gutterBottom>
        Deluge Integration
      </Typography>
      {requestError && (
        <Alert severity="error" sx={{ mb: 2 }}>
          {requestError}
        </Alert>
      )}
      <Typography
        variant="body2"
        sx={{
          color: 'text.secondary',
          mb: 2,
        }}
      >
        Connect to your Deluge Web UI to automatically update torrent storage paths when books are
        reorganized, version-swapped, or undone.
      </Typography>
      <Divider sx={{ mb: 2 }} />

      {lockedSettings.length > 0 && (
        <Alert severity="info" sx={{ mb: 2 }}>
          <Typography variant="body2">
            These Deluge settings are set by the server and override anything saved here on every
            start. To manage one through the API instead, remove it from the place named and
            restart.
          </Typography>
          <Box component="ul" sx={{ m: 0, mt: 1, pl: 3 }}>
            {lockedSettings.map((s) => (
              <li key={s.key}>
                <Typography variant="body2">
                  <strong>{s.label}</strong> ({s.key}): set by {describeLock(settingLocks[s.key])}
                </Typography>
              </li>
            ))}
          </Box>
        </Alert>
      )}

      <Grid container spacing={2}>
        <Grid
          size={{
            xs: 12,
            sm: 8,
          }}
        >
          <TextField
            fullWidth
            label="Deluge Web URL"
            placeholder="http://<deluge-host>:8112"
            value={urlDraft}
            disabled={instance === undefined || saving || !!urlLock}
            onChange={(e) => setUrlDraft(e.target.value)}
            helperText={
              urlLock
                ? `Locked: set by ${describeLock(urlLock)}, which overrides any saved value.`
                : "The Deluge integration's Web UI address."
            }
            size="small"
          />
          <TextField
            fullWidth
            sx={{ mt: 2 }}
            type="password"
            autoComplete="new-password"
            label="Deluge Web password"
            value={passwordDraft}
            disabled={instance === undefined || saving || !!passwordLock}
            onChange={(e) => setPasswordDraft(e.target.value)}
            placeholder={instance?.secrets_set?.password ? 'Saved; type to replace' : ''}
            helperText={
              passwordLock
                ? `Locked: set by ${describeLock(passwordLock)}.`
                : instance?.secrets_set?.password
                  ? 'A password is saved. Leave blank to keep it.'
                  : "No password saved: Deluge's default password (deluge) is used."
            }
            size="small"
          />
          <Button
            sx={{ mt: 1 }}
            variant="contained"
            size="small"
            onClick={() => void handleSave()}
            disabled={instance === undefined || saving || !dirty || urlDraft.trim() === ''}
          >
            {saving ? 'Saving…' : 'Save connection'}
          </Button>
          {instanceError && (
            <Alert severity="error" sx={{ mt: 1 }} data-testid="deluge-instance-error">
              {instanceError}
            </Alert>
          )}
          {saveNotice && (
            <Alert severity="success" sx={{ mt: 1 }} onClose={() => setSaveNotice('')}>
              {saveNotice}
            </Alert>
          )}
        </Grid>
        <Grid
          size={{
            xs: 12,
            sm: 4,
          }}
        >
          <Box sx={{ display: 'flex', gap: 1, alignItems: 'center', height: '100%' }}>
            {status?.configured ? (
              <Chip label="Configured" color="success" size="small" />
            ) : (
              <Chip label="Not Configured" color="default" size="small" />
            )}
          </Box>
        </Grid>
      </Grid>

      <Box sx={{ mt: 2, display: 'flex', gap: 1, alignItems: 'center' }}>
        <Button
          variant="outlined"
          onClick={handleTestConnection}
          disabled={!status?.configured || testing}
        >
          {testing ? 'Testing...' : 'Test Connection'}
        </Button>
        <Button variant="outlined" onClick={handleLoadTorrents} disabled={!status?.configured}>
          View Torrents
        </Button>
      </Box>

      {testResult && (
        <Alert severity={testResult.connected ? 'success' : 'error'} sx={{ mt: 2 }}>
          {testResult.connected
            ? 'Connected to Deluge successfully!'
            : `Connection failed: ${testResult.error || 'Unknown error'}`}
        </Alert>
      )}

      {showTorrents && (
        <Box sx={{ mt: 3 }}>
          <Typography variant="subtitle1" gutterBottom>
            Torrents ({Object.keys(torrents).length})
          </Typography>
          <TableContainer component={Paper} sx={{ maxHeight: 400 }}>
            <Table size="small" stickyHeader>
              <TableHead>
                <TableRow>
                  <TableCell>Name</TableCell>
                  <TableCell>State</TableCell>
                  <TableCell>Progress</TableCell>
                  <TableCell>Save Path</TableCell>
                  <TableCell>Hash</TableCell>
                  <TableCell />
                </TableRow>
              </TableHead>
              <TableBody>
                {Object.entries(torrents).map(([id, t]) => (
                  <TableRow key={id}>
                    <TableCell>{t.name}</TableCell>
                    <TableCell>
                      <Chip
                        label={t.state}
                        size="small"
                        color={
                          t.state === 'Seeding'
                            ? 'success'
                            : t.state === 'Downloading'
                              ? 'primary'
                              : 'default'
                        }
                      />
                    </TableCell>
                    <TableCell>{Math.round(t.progress)}%</TableCell>
                    <TableCell>
                      <Typography
                        variant="caption"
                        noWrap
                        sx={{
                          fontFamily: 'monospace',
                        }}
                      >
                        {t.save_path}
                      </Typography>
                    </TableCell>
                    <TableCell>
                      <Typography
                        variant="caption"
                        noWrap
                        sx={{
                          fontFamily: 'monospace',
                        }}
                      >
                        {t.hash?.slice(0, 12)}...
                      </Typography>
                    </TableCell>
                    <TableCell>
                      {t.content_path && t.progress >= 100 && t.state !== 'Moving' && (
                        <Button
                          size="small"
                          component={RouterLink}
                          to={importDialogPath(t.content_path)}
                          aria-label={`Import ${t.name}`}
                        >
                          Import
                        </Button>
                      )}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </TableContainer>
        </Box>
      )}

      <Box sx={{ mt: 3 }}>
        <Typography
          variant="subtitle1"
          gutterBottom
          sx={{
            fontWeight: 600,
          }}
        >
          Bulk Import
        </Typography>
        <Typography
          variant="body2"
          sx={{
            color: 'text.secondary',
            mb: 2,
          }}
        >
          Import all pending Deluge files (those with a torrent hash but not yet copied to the
          library).
        </Typography>
        <Button variant="outlined" onClick={handleBulkImport} disabled={importing}>
          {importing ? 'Importing…' : 'Import Unimported'}
        </Button>
        {importResult && (
          <Alert severity={importResult.failed > 0 ? 'warning' : 'success'} sx={{ mt: 2 }}>
            Total: {importResult.total} — Imported: {importResult.imported} — Failed:{' '}
            {importResult.failed}
          </Alert>
        )}
      </Box>
    </Box>
  );
}
