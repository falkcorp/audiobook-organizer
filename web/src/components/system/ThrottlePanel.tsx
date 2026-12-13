// file: web/src/components/system/ThrottlePanel.tsx
// guid: 7d2f4c1e-3b9a-4e68-a5c0-91f6d8b2e473

import { useCallback, useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Card,
  CardContent,
  CardHeader,
  Chip,
  CircularProgress,
  Stack,
  Typography,
} from '@mui/material';
import RefreshIcon from '@mui/icons-material/Refresh';
import * as api from '../../services/api';
import { BOOKS_PERMISSIONS } from '../../generated/permissions';
import { useHasPermission } from '../../hooks/useLibraryPermission';

/**
 * The buttons' gate. A release is DELETE /api/core/v1/integrations/metadata/
 * instances/{id}/hold, an instance route, which needs HEAD's settings.manage
 * atom (its seven core scopes); core checks it again on the request.
 */
export const THROTTLE_RESET_PERMISSION = BOOKS_PERMISSIONS.SETTINGS_MANAGE;

/** Holds last minutes to hours, so a slow poll is enough (the ask was ~4h). */
export const THROTTLE_POLL_MS = 4 * 60 * 60 * 1000;

/** The scope of the op that is running: one provider id, or every hold. */
const ALL = '\u0000all';

function formatRemaining(seconds: number): string {
  if (seconds <= 0) return 'expiring';
  const h = Math.floor(seconds / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  if (h > 0) return `${h}h ${m}m left`;
  if (m > 0) return `${m}m left`;
  return `${seconds}s left`;
}

/**
 * Lists the metadata providers currently on hold (quota, auth or rate limit) and
 * releases them through core's hold route (one DELETE per provider; Reset all
 * releases each listed hold in turn). The buttons stay disabled until the
 * releases settle, then the list is refetched.
 */
export function ThrottlePanel() {
  const mayReset = useHasPermission(THROTTLE_RESET_PERMISSION);
  const [holds, setHolds] = useState<api.ProviderThrottle[]>([]);
  const [loading, setLoading] = useState(true);
  const [resetting, setResetting] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const mounted = useRef(true);

  const load = useCallback(async () => {
    try {
      const list = await api.getProviderThrottles();
      if (mounted.current) setHolds(list);
    } catch (e) {
      if (mounted.current) setError(e instanceof Error ? e.message : 'Failed to load throttles');
    } finally {
      if (mounted.current) setLoading(false);
    }
  }, []);

  useEffect(() => {
    mounted.current = true;
    void load();
    const timer = setInterval(() => void load(), THROTTLE_POLL_MS);
    return () => {
      mounted.current = false;
      clearInterval(timer);
    };
  }, [load]);

  const reset = async (provider?: string) => {
    setResetting(provider ?? ALL);
    setError(null);
    const targets = provider ? [provider] : holds.map((h) => h.provider_id);
    const failures: string[] = [];
    for (const id of targets) {
      try {
        await api.releaseProviderHold(id);
      } catch (e) {
        failures.push(
          targets.length > 1
            ? `${id}: ${e instanceof Error ? e.message : String(e)}`
            : e instanceof Error
              ? e.message
              : 'Failed to reset throttle'
        );
      }
    }
    if (failures.length > 0 && mounted.current) setError(failures.join('; '));
    try {
      await load();
    } finally {
      if (mounted.current) setResetting(null);
    }
  };

  const busy = resetting !== null;

  return (
    <Card sx={{ mb: 3 }} data-testid="throttle-panel">
      <CardHeader
        title="Provider Throttles"
        subheader="Metadata providers on hold after a quota, auth or rate-limit failure. A hold ends on expiry or on the next successful call; Reset now releases it early."
        action={
          <Stack direction="row" spacing={1}>
            <Button
              size="small"
              startIcon={<RefreshIcon />}
              disabled={loading || busy}
              onClick={() => void load()}
            >
              Refresh
            </Button>
            <Button
              size="small"
              variant="outlined"
              color="warning"
              disabled={!mayReset || busy || holds.length === 0}
              onClick={() => void reset()}
            >
              Reset all
            </Button>
          </Stack>
        }
      />
      <CardContent>
        {error && (
          <Alert severity="error" sx={{ mb: 1.5 }} onClose={() => setError(null)}>
            {error}
          </Alert>
        )}
        {loading ? (
          <CircularProgress size={24} />
        ) : holds.length === 0 ? (
          <Typography variant="body2" sx={{ color: 'text.secondary' }}>
            No providers are on hold.
          </Typography>
        ) : (
          <Stack spacing={1}>
            {holds.map((h) => (
              <Box
                key={h.provider_id}
                data-testid={`throttle-${h.provider_id}`}
                sx={{ display: 'flex', alignItems: 'center', gap: 1, flexWrap: 'wrap' }}
              >
                <Box sx={{ flex: 1 }}>
                  <Typography variant="body2" sx={{ fontWeight: 'medium' }}>
                    {h.provider_id}
                    <Chip size="small" label={h.reason} sx={{ ml: 1 }} />
                    <Chip
                      size="small"
                      variant="outlined"
                      label={formatRemaining(h.seconds_remaining)}
                      sx={{ ml: 1 }}
                    />
                  </Typography>
                  {h.detail && (
                    <Typography variant="caption" sx={{ color: 'text.secondary' }}>
                      {h.detail}
                    </Typography>
                  )}
                </Box>
                <Button
                  size="small"
                  variant="outlined"
                  disabled={!mayReset || busy}
                  onClick={() => void reset(h.provider_id)}
                >
                  {resetting === h.provider_id ? 'Resetting…' : 'Reset now'}
                </Button>
              </Box>
            ))}
          </Stack>
        )}
      </CardContent>
    </Card>
  );
}
