// file: web/src/components/settings/AutoUpdateSection.tsx
// guid: f8e2d4c6-b3a1-4f7e-9c2d-5a8b6e3f1d90

import { useState, useEffect, useRef } from 'react';
import {
  Box,
  Paper,
  Typography,
  Grid,
  Alert,
  FormControlLabel,
  Switch,
  TextField,
  MenuItem,
  Button,
  Stack,
  CircularProgress,
  Dialog,
  DialogTitle,
  DialogContent,
  DialogActions,
} from '@mui/material';
import {
  createUpdaterClient,
  UpdaterRequestError,
  type UpdaterClient,
  type UpdaterStatus,
} from '../../services/coreUpdater';
import { useSignInRequiredForAction } from '../../hooks/useSignInRequiredForAction';
import type { SettingsState } from '../../modules/books/pages/settingsState';

// The updater is core's since the F8-04b flip (/api/core/v1/updater*). One
// client for the page; a test hands its own (AutoUpdateSectionProps.client).
const defaultClient: UpdaterClient = createUpdaterClient();

interface AutoUpdateSectionProps {
  settings: {
    autoUpdateEnabled: boolean;
    autoUpdateChannel: string;
    autoUpdateCheckMinutes: number;
  };
  setSettings: React.Dispatch<React.SetStateAction<SettingsState>>;
  /** The core updater client; the page's own by default. */
  client?: UpdaterClient;
  /** How long to wait between status reads while a check runs (tests shorten it). */
  pollMs?: number;
}

/**
 * The release tracks (core.updater.channel). One build moves through them: every merge is
 * bleeding edge, the newest one the nightly tests pass becomes nightly, and a nightly that
 * holds up becomes stable.
 */
const UPDATE_CHANNELS: Record<string, { label: string; help: string }> = {
  stable: { label: 'Stable', help: 'A nightly build that has held up for a few days.' },
  nightly: { label: 'Nightly', help: 'The newest build that passed the full nightly tests.' },
  'bleeding-edge': { label: 'Bleeding edge', help: 'Every build, as soon as it is published.' },
};

/** The names bleeding edge had before the tracks; an imported settings file may hold one. */
const LEGACY_BLEEDING_EDGE = ['develop', 'prerelease'];

/** A check is a task: the status is re-read this many times, pollMs apart, until it moves. */
const CHECK_POLLS = 15;

/** Release-note sentence of the R0 updater hotfix: unattended runs only check. */
const AUTO_APPLY_PAUSED_MESSAGE =
  'Automatic updates now only check for a new release and notify you; apply updates from Settings.';

/** Shown when the running binary is a local build (a git describe suffix). */
const LOCAL_BUILD_MESSAGE = 'Local build, not compared with releases.';

/** Shown when core.updater.mode is off: no check, no apply. */
const UPDATER_OFF_MESSAGE =
  'The updater is off (core.updater.mode is off): it checks for nothing and installs nothing. Set core.updater.mode to check to use it.';

/**
 * Shown when the service cannot write the directory its binary is in (production runs a
 * root-owned /usr/local/bin under a service user): updates are installed by the deploy
 * tooling, not from here.
 */
const NOT_WRITABLE_MESSAGE =
  'This server cannot replace its own binary (its directory is not writable by the service). Install updates with the deploy tooling.';

/** Shown once an apply was accepted: the task downloads, checks and swaps, then restarts. */
const APPLY_STARTED_MESSAGE =
  'Update started. The server restarts when it is installed; this page will be unavailable for a moment.';

/** The text of a refusal: the server's detail for a core problem, else the message. */
function errorText(e: unknown, fallback: string): string {
  if (e instanceof UpdaterRequestError) return e.detail || e.code || fallback;
  return e instanceof Error ? e.message : fallback;
}

export function AutoUpdateSection({
  settings,
  setSettings,
  client = defaultClient,
  pollMs = 1000,
}: AutoUpdateSectionProps) {
  const [updateInfo, setUpdateInfo] = useState<UpdaterStatus | null>(null);
  const [checking, setChecking] = useState(false);
  const [applying, setApplying] = useState(false);
  const [applyStarted, setApplyStarted] = useState(false);
  const gate = useSignInRequiredForAction();
  const [error, setError] = useState<string | null>(null);
  const [confirmOpen, setConfirmOpen] = useState(false);
  // A local build is never compared with releases, so the operator names the
  // version to apply; the server refuses an unnamed apply on a local build.
  const [applyVersion, setApplyVersion] = useState('');

  const channel = LEGACY_BLEEDING_EDGE.includes(settings.autoUpdateChannel)
    ? 'bleeding-edge'
    : settings.autoUpdateChannel;
  const localBuild = updateInfo?.local_build === true;
  const updaterOff = updateInfo?.mode === 'off';
  const notWritable = updateInfo?.disabled_reason === 'binary_not_writable';
  const namedVersion = applyVersion.trim();
  const canApply =
    !updaterOff &&
    !notWritable &&
    (localBuild ? namedVersion !== '' : updateInfo?.available === true);
  const applyTarget = localBuild ? namedVersion : updateInfo?.latest;
  // The setting asks for automatic apply, which this build pauses. The saved
  // setting comes back from the server; the switch shows an unsaved change.
  const autoApplyPaused = settings.autoUpdateEnabled || updateInfo?.auto_apply_paused === true;

  // The check's poll wait: cleared on unmount, and the poll stops there, so no
  // timer or status read outlives the panel.
  const pollTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (pollTimerRef.current !== null) clearTimeout(pollTimerRef.current);
    };
  }, []);
  const waitForPoll = (ms: number) =>
    new Promise<void>((resolve) => {
      pollTimerRef.current = setTimeout(resolve, ms);
    });

  useEffect(() => {
    client
      .status()
      .then(setUpdateInfo)
      .catch((err) => console.error('Failed to get update status:', err));
  }, [client]);

  // A check only enqueues the core.updater.check task (202); the status moves
  // when the task has asked the release source. It is re-read until
  // last_checked or last_error changes, a bounded number of times.
  const handleCheck = async () => {
    setChecking(true);
    setError(null);
    try {
      const before = updateInfo ?? (await client.status());
      await client.check();
      let latest = before;
      for (let i = 0; i < CHECK_POLLS; i++) {
        await waitForPoll(pollMs);
        if (!mountedRef.current) return;
        latest = await client.status();
        if (latest.last_checked !== before.last_checked || latest.last_error !== before.last_error)
          break;
      }
      setUpdateInfo(latest);
      if (latest.last_error) setError(`Check failed: ${latest.last_error}`);
    } catch (e) {
      setError(errorText(e, 'Check failed'));
    } finally {
      setChecking(false);
    }
  };

  // An apply enqueues core.updater.apply (202). Every refusal that needs no
  // network (updater off, nothing newer, a binary the service cannot write)
  // comes back here as a 409 before a task exists.
  const handleApply = async () => {
    setConfirmOpen(false);
    setApplying(true);
    setError(null);
    try {
      await client.apply(localBuild ? namedVersion : undefined);
      setApplyStarted(true);
    } catch (e) {
      if (gate.refuse(e)) return;
      if (e instanceof UpdaterRequestError && e.code === 'binary_not_writable') {
        setUpdateInfo((prev) =>
          prev ? { ...prev, disabled_reason: 'binary_not_writable' } : prev
        );
        return;
      }
      setError(errorText(e, 'Update failed'));
    } finally {
      setApplying(false);
    }
  };

  return (
    <Paper sx={{ mt: 4, p: 3 }}>
      <Typography variant="h6" gutterBottom>
        Updates
      </Typography>

      <Grid container spacing={2}>
        <Grid size={12}>
          <Typography
            variant="body2"
            sx={{
              color: 'text.secondary',
              mb: 1,
            }}
          >
            Current version: <strong>{updateInfo?.current || 'loading...'}</strong>
          </Typography>
          {autoApplyPaused && (
            <Alert severity="info" sx={{ mb: 2 }}>
              {AUTO_APPLY_PAUSED_MESSAGE}
            </Alert>
          )}
          {localBuild && (
            <Alert severity="info" sx={{ mb: 2 }}>
              {LOCAL_BUILD_MESSAGE}
            </Alert>
          )}
          {updaterOff && (
            <Alert severity="info" sx={{ mb: 2 }}>
              {UPDATER_OFF_MESSAGE}
            </Alert>
          )}
          {notWritable && (
            <Alert severity="warning" sx={{ mb: 2 }}>
              {NOT_WRITABLE_MESSAGE}
            </Alert>
          )}
          {updateInfo?.available && (
            <Alert severity="info" sx={{ mb: 2 }}>
              Update available: {updateInfo.latest}
            </Alert>
          )}
          {applyStarted && (
            <Alert severity="success" sx={{ mb: 2 }}>
              {APPLY_STARTED_MESSAGE}
            </Alert>
          )}
          {gate.notice && <Box sx={{ mb: 2 }}>{gate.notice}</Box>}
          {error && (
            <Alert severity="error" sx={{ mb: 2 }}>
              {error}
            </Alert>
          )}
        </Grid>

        <Grid
          size={{
            xs: 12,
            sm: 6,
          }}
        >
          <FormControlLabel
            control={
              <Switch
                checked={settings.autoUpdateEnabled}
                onChange={(e) =>
                  setSettings((prev) => ({
                    ...prev,
                    autoUpdateEnabled: e.target.checked,
                  }))
                }
              />
            }
            label="Enable automatic updates"
          />
        </Grid>

        <Grid
          size={{
            xs: 12,
            sm: 6,
          }}
        >
          <TextField
            select
            fullWidth
            label="Update channel"
            value={channel}
            helperText={UPDATE_CHANNELS[channel]?.help}
            onChange={(e) =>
              setSettings((prev) => ({
                ...prev,
                autoUpdateChannel: e.target.value,
              }))
            }
            size="small"
          >
            {Object.entries(UPDATE_CHANNELS).map(([value, { label }]) => (
              <MenuItem key={value} value={value}>
                {label}
              </MenuItem>
            ))}
          </TextField>
        </Grid>

        <Grid
          size={{
            xs: 12,
            sm: 4,
          }}
        >
          <TextField
            fullWidth
            type="number"
            label="Check interval (minutes)"
            value={settings.autoUpdateCheckMinutes}
            onChange={(e) =>
              setSettings((prev) => ({
                ...prev,
                autoUpdateCheckMinutes: parseInt(e.target.value) || 60,
              }))
            }
            size="small"
            slotProps={{
              htmlInput: { min: 1 },
            }}
          />
        </Grid>

        {localBuild && (
          <Grid
            size={{
              xs: 12,
              sm: 6,
            }}
          >
            <TextField
              fullWidth
              label="Version to apply"
              placeholder="v0.0.0"
              helperText="A local build applies only the release you name."
              value={applyVersion}
              onChange={(e) => setApplyVersion(e.target.value)}
              size="small"
            />
          </Grid>
        )}

        <Grid size={12}>
          <Stack
            direction="row"
            spacing={2}
            sx={{
              alignItems: 'center',
            }}
          >
            <Button variant="outlined" onClick={handleCheck} disabled={checking || updaterOff}>
              {checking ? <CircularProgress size={20} sx={{ mr: 1 }} /> : null}
              Check Now
            </Button>
            {canApply && (
              <Button
                variant="contained"
                color="warning"
                onClick={() => setConfirmOpen(true)}
                disabled={applying || applyStarted || gate.blocked}
              >
                {applying ? <CircularProgress size={20} sx={{ mr: 1 }} /> : null}
                Update Now
              </Button>
            )}
            {updateInfo?.last_checked && (
              <Typography
                variant="caption"
                sx={{
                  color: 'text.secondary',
                }}
              >
                Last checked: {new Date(updateInfo.last_checked).toLocaleString()}
              </Typography>
            )}
          </Stack>
        </Grid>
      </Grid>

      <Dialog open={confirmOpen} onClose={() => setConfirmOpen(false)}>
        <DialogTitle>Apply Update</DialogTitle>
        <DialogContent>
          <Typography>
            This will download and apply the update to version <strong>{applyTarget}</strong>, then
            restart the server. The page will be temporarily unavailable.
          </Typography>
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setConfirmOpen(false)}>Cancel</Button>
          <Button onClick={handleApply} color="warning" variant="contained">
            Update and Restart
          </Button>
        </DialogActions>
      </Dialog>
    </Paper>
  );
}
