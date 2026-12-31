// file: web/src/components/system/MaintenanceTabFrame.tsx
// guid: 6da5739b-20a9-48e1-937f-64ed0c09b569

// F9-04 slice 1: the shell half of the Maintenance tab. It moves to
// core/web/packages/shell/src/pages/ once the flips and F9-05 land; until then it
// still calls the HEAD routes through services/api.

import { useEffect, useState, useCallback, useRef } from 'react';
import type { ReactNode } from 'react';
import {
  Alert,
  Box,
  Button,
  Card,
  CardContent,
  CardHeader,
  Chip,
  CircularProgress,
  FormControlLabel,
  Stack,
  Switch,
  TextField,
  Typography,
  useMediaQuery,
  useTheme,
} from '@mui/material';
import PlayArrowIcon from '@mui/icons-material/PlayArrow';
import * as api from '../../services/api';

function MaintenanceWindowCard() {
  const [status, setStatus] = useState<api.MaintenanceWindowStatus | null>(null);
  const [config, setConfig] = useState<api.MaintenanceWindowConfig>({
    enabled: false,
    window_start: 1,
    window_end: 4,
  });
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [successMsg, setSuccessMsg] = useState<string | null>(null);
  const [successSeverity, setSuccessSeverity] = useState<'success' | 'info'>('success');
  const timeoutRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const isUnmountedRef = useRef(false);

  const loadStatus = useCallback(async () => {
    try {
      const s = await api.getMaintenanceWindowStatus();
      setStatus(s);
      setConfig({ enabled: s.enabled, window_start: s.window_start, window_end: s.window_end });
    } catch {
      // degrade silently if backend endpoint not yet deployed
    }
  }, []);

  useEffect(() => {
    loadStatus();
  }, [loadStatus]);

  // Cleanup timeouts on unmount
  useEffect(() => {
    return () => {
      isUnmountedRef.current = true;
      if (timeoutRef.current) {
        clearTimeout(timeoutRef.current);
        timeoutRef.current = null;
      }
    };
  }, []);

  const handleSave = async () => {
    setSaving(true);
    setError(null);
    setSuccessMsg(null);
    try {
      await api.updateMaintenanceWindowConfig(config);
      setSuccessMsg('Maintenance window settings saved');
      setSuccessSeverity('success');
      await loadStatus();
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to save');
    } finally {
      setSaving(false);
    }
  };

  const handleRunNow = async () => {
    setError(null);
    setSuccessMsg(null);
    try {
      const result = await api.runMaintenanceWindow();
      // A run that was already going is reported, not restarted.
      setSuccessMsg(result?.message ?? 'Maintenance window triggered');
      setSuccessSeverity(result?.folded ? 'info' : 'success');
      // Clear any existing timeout
      if (timeoutRef.current) {
        clearTimeout(timeoutRef.current);
      }
      // Schedule load with cleanup protection
      timeoutRef.current = setTimeout(() => {
        if (!isUnmountedRef.current) {
          loadStatus();
        }
        timeoutRef.current = null;
      }, 1000);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to trigger');
    }
  };

  const nextRunLabel = status?.next_run_estimate
    ? new Date(status.next_run_estimate).toLocaleString()
    : '—';
  const lastRunLabel = status?.last_run_date || 'Never';

  return (
    <Card sx={{ mb: 3 }}>
      <CardHeader
        title="Maintenance Window"
        subheader={`Last run: ${lastRunLabel} · Next run: ${nextRunLabel}`}
        action={
          status?.currently_running ? <CircularProgress size={20} sx={{ mt: 1, mr: 1 }} /> : null
        }
      />
      <CardContent>
        {error && (
          <Alert severity="error" sx={{ mb: 1.5 }} onClose={() => setError(null)}>
            {error}
          </Alert>
        )}
        {successMsg && (
          <Alert severity={successSeverity} sx={{ mb: 1.5 }} onClose={() => setSuccessMsg(null)}>
            {successMsg}
          </Alert>
        )}
        <Box sx={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: 2 }}>
          <FormControlLabel
            control={
              <Switch
                checked={config.enabled}
                onChange={(e) => setConfig((c) => ({ ...c, enabled: e.target.checked }))}
              />
            }
            label="Enabled"
          />
          <TextField
            label="Start hour (0-23)"
            type="number"
            size="small"
            value={config.window_start}
            onChange={(e) =>
              setConfig((c) => ({
                ...c,
                window_start: Math.min(23, Math.max(0, parseInt(e.target.value) || 0)),
              }))
            }
            sx={{ width: 155 }}
            slotProps={{
              htmlInput: { min: 0, max: 23 },
            }}
          />
          <TextField
            label="End hour (0-23)"
            type="number"
            size="small"
            value={config.window_end}
            onChange={(e) =>
              setConfig((c) => ({
                ...c,
                window_end: Math.min(23, Math.max(0, parseInt(e.target.value) || 0)),
              }))
            }
            sx={{ width: 155 }}
            slotProps={{
              htmlInput: { min: 0, max: 23 },
            }}
          />
          <Button variant="outlined" onClick={handleSave} disabled={saving}>
            {saving ? 'Saving…' : 'Save'}
          </Button>
          <Button
            variant="contained"
            startIcon={<PlayArrowIcon />}
            onClick={handleRunNow}
            disabled={status?.currently_running ?? false}
          >
            Run Maintenance Now
          </Button>
        </Box>
      </CardContent>
    </Card>
  );
}

const categoryLabels: Record<string, string> = {
  library: 'Library',
  sync: 'Sync',
  maintenance: 'Maintenance',
};
const categoryOrder = ['library', 'sync', 'maintenance'];

// ─── MaintenanceTab ───────────────────────────────────────────────────────────

export interface MaintenanceTabFrameProps {
  /** Rendered above the explanatory text (ABO: the Optimize Library card). */
  leading?: ReactNode;
  /** Rendered between the maintenance-window card and the task list (ABO: the books jobs). */
  children?: ReactNode;
}

/**
 * The shell half of the Maintenance tab (07 §7.11 FE8-6): the maintenance
 * window and the registered-task controls. The books jobs arrive as slots, so
 * this file imports no audiobook code.
 */
const HELD_TEXT: Record<NonNullable<api.TaskInfo['held']>, string> = {
  all: 'Another setting keeps this task from starting on its own. Its nightly switch is in Settings, under Maintenance Window.',
  timer: 'Its timer is off right now because of another setting. It still runs in the maintenance window.',
  window: 'Skipped in the maintenance window: its nightly switch in Settings, under Maintenance Window, is off. Its timer still runs.',
};

export function MaintenanceTabFrame({ leading, children }: MaintenanceTabFrameProps) {
  const theme = useTheme();
  const isMobile = useMediaQuery(theme.breakpoints.down('sm'));
  const [tasks, setTasks] = useState<api.TaskInfo[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [runningTask, setRunningTask] = useState<string | null>(null);
  const [successMsg, setSuccessMsg] = useState<string | null>(null);
  const timeoutRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const intervalRef = useRef<ReturnType<typeof setInterval> | null>(null);
  const isUnmountedRef = useRef(false);

  const fetchTasks = useCallback(async () => {
    try {
      const data = await api.getRegisteredTasks();
      setTasks(data);
      setError(null);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to load tasks');
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    fetchTasks();
    intervalRef.current = setInterval(fetchTasks, 10000);
    return () => {
      if (intervalRef.current) {
        clearInterval(intervalRef.current);
        intervalRef.current = null;
      }
    };
  }, [fetchTasks]);

  // Cleanup timeouts on unmount
  useEffect(() => {
    return () => {
      isUnmountedRef.current = true;
      if (timeoutRef.current) {
        clearTimeout(timeoutRef.current);
        timeoutRef.current = null;
      }
    };
  }, []);

  const handleRun = async (name: string) => {
    setRunningTask(name);
    setSuccessMsg(null);
    try {
      await api.runTask(name);
      setSuccessMsg(`Task "${name}" started`);
      // Clear any existing timeout
      if (timeoutRef.current) {
        clearTimeout(timeoutRef.current);
      }
      // Schedule fetch with cleanup protection
      timeoutRef.current = setTimeout(() => {
        if (!isUnmountedRef.current) {
          fetchTasks();
        }
        timeoutRef.current = null;
      }, 1000);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to run task');
    } finally {
      setRunningTask(null);
    }
  };

  const handleToggle = async (name: string, enabled: boolean) => {
    try {
      await api.updateTaskConfig(name, { enabled });
      fetchTasks();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to update task');
    }
  };

  const handleIntervalChange = async (name: string, minutes: number) => {
    try {
      await api.updateTaskConfig(name, { interval_minutes: minutes });
      fetchTasks();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to update interval');
    }
  };

  const handleMaintenanceWindowToggle = async (name: string, runInMaintenanceWindow: boolean) => {
    try {
      await api.updateTaskConfig(name, { run_in_maintenance_window: runInMaintenanceWindow });
      fetchTasks();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to update maintenance window setting');
    }
  };

  const handlePriorityChange = async (name: string, priority: number) => {
    try {
      await api.updateTaskConfig(name, { window_priority: priority });
      fetchTasks();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to update priority');
    }
  };

  const grouped = categoryOrder
    .map((cat) => ({
      category: cat,
      label: categoryLabels[cat] || cat,
      tasks: tasks.filter((t) => t.category === cat),
    }))
    .filter((g) => g.tasks.length > 0);

  return (
    <Box>
      {leading}

      <Typography
        variant="body2"
        sx={{
          color: 'text.secondary',
          mb: 2,
        }}
      >
        Configure and manually trigger background tasks. Tasks marked "Maint. Window" run
        automatically during the scheduled maintenance window.
      </Typography>

      <MaintenanceWindowCard />

      {children}

      {error && (
        <Alert severity="error" sx={{ mb: 2 }} onClose={() => setError(null)}>
          {error}
        </Alert>
      )}
      {successMsg && (
        <Alert severity="success" sx={{ mb: 2 }} onClose={() => setSuccessMsg(null)}>
          {successMsg}
        </Alert>
      )}

      {loading ? (
        <Typography>Loading tasks…</Typography>
      ) : (
        <Stack spacing={4}>
          {grouped.map((group) => (
            <Box key={group.category}>
              <Typography variant="h6" sx={{ mb: 1 }}>
                {group.label}
              </Typography>
              <Stack spacing={1}>
                {group.tasks.map((task) => (
                  <Card key={task.name} variant="outlined">
                    <CardContent sx={{ py: 1.5, '&:last-child': { pb: 1.5 } }}>
                      <Box sx={{ mb: 0.5, display: 'flex', alignItems: 'center', gap: 1 }}>
                        {task.is_running && <CircularProgress size={14} />}
                        <Typography variant="subtitle2" sx={{ flexGrow: 1 }}>
                          {task.description}
                        </Typography>
                      </Box>
                      <Typography
                        variant="caption"
                        sx={{
                          color: 'text.secondary',
                        }}
                      >
                        {task.name}
                        {task.last_run &&
                          ` · Last run: ${new Date(task.last_run).toLocaleString()}`}
                      </Typography>
                      <Box
                        sx={[
                          {
                            display: 'flex',
                            flexWrap: 'wrap',
                            alignItems: 'center',
                            gap: 1,
                          },
                          isMobile
                            ? {
                                mt: 1,
                              }
                            : {
                                mt: 0.5,
                              },
                        ]}
                      >
                        <FormControlLabel
                          control={
                            <Switch
                              size="small"
                              checked={task.enabled}
                              disabled={!!task.locked_by}
                              onChange={(e) => handleToggle(task.name, e.target.checked)}
                            />
                          }
                          label="Enabled"
                          sx={{ mx: 0 }}
                        />

                        {task.interval_minutes > 0 && (
                          <TextField
                            label="Interval (min)"
                            type="number"
                            size="small"
                            value={task.interval_minutes}
                            disabled={!!task.locked_by}
                            onChange={(e) => {
                              const val = parseInt(e.target.value, 10);
                              if (val > 0) handleIntervalChange(task.name, val);
                            }}
                            sx={{ width: 120 }}
                            slotProps={{
                              htmlInput: { min: 1 },
                            }}
                          />
                        )}

                        {task.daily_at && (
                          <Typography variant="body2" color="text.secondary">
                            Daily at {task.daily_at} (server time)
                          </Typography>
                        )}

                        <FormControlLabel
                          control={
                            <Switch
                              size="small"
                              checked={task.run_in_maintenance_window}
                              disabled={!!task.locked_by}
                              onChange={(e) =>
                                handleMaintenanceWindowToggle(task.name, e.target.checked)
                              }
                            />
                          }
                          label="Maint. Window"
                          sx={{ mx: 0 }}
                        />

                        {task.run_in_maintenance_window && (
                          <TextField
                            key={`priority-${task.window_priority}`}
                            label="Priority (1-100)"
                            type="number"
                            size="small"
                            defaultValue={task.window_priority}
                            disabled={!!task.locked_by}
                            title="Higher runs first in the maintenance window"
                            onKeyDown={(e) => {
                              if (e.key === 'Enter') (e.target as HTMLInputElement).blur();
                            }}
                            onBlur={(e) => {
                              const val = parseInt(e.target.value, 10);
                              if (val >= 1 && val <= 100) {
                                if (val !== task.window_priority) handlePriorityChange(task.name, val);
                              } else {
                                e.target.value = String(task.window_priority);
                              }
                            }}
                            sx={{ width: 130 }}
                            slotProps={{
                              htmlInput: { min: 1, max: 100 },
                            }}
                          />
                        )}

                        <Chip
                          size="small"
                          label={
                            task.locked_by
                              ? `Set by ${task.locked_by}`
                              : task.held === 'all'
                                ? 'Off right now'
                                : task.enabled
                                  ? 'Active'
                                  : 'Disabled'
                          }
                          color={task.enabled && task.held !== 'all' ? 'success' : 'default'}
                          variant="outlined"
                        />

                        <Button
                          variant="contained"
                          size="small"
                          fullWidth={isMobile}
                          startIcon={
                            task.is_running ? (
                              <CircularProgress size={14} color="inherit" />
                            ) : (
                              <PlayArrowIcon />
                            )
                          }
                          disabled={runningTask === task.name || task.is_running}
                          onClick={() => handleRun(task.name)}
                        >
                          {runningTask === task.name ? 'Starting…' : 'Run Now'}
                        </Button>
                      </Box>
                      {task.held && (
                        <Typography variant="body2" sx={{ color: 'text.secondary', mt: 0.5 }}>
                          {HELD_TEXT[task.held]}
                        </Typography>
                      )}
                    </CardContent>
                  </Card>
                ))}
              </Stack>
            </Box>
          ))}
        </Stack>
      )}
    </Box>
  );
}
