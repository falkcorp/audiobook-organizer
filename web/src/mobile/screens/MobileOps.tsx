// file: web/src/mobile/screens/MobileOps.tsx
// version: 1.0.1
// guid: fd8432ae-f86d-4674-ba1d-95194241327b
// last-edited: 2026-12-06
//
// Recent operations from core's task timeline (GET /api/core/v1/tasks/timeline): running first, then the
// rest newest first, with progress and the error line for failures. Read-only
// in v1; it refreshes every 15 seconds while the screen is open.

import { useEffect } from 'react';
import { Card, CardContent, Chip, LinearProgress, Stack, Typography } from '@mui/material';
import { getOperationTimeline, type OperationV2 } from '../../services/api';
import { LoadFrame } from '../components';
import { sortOps } from '../ops';
import { useLoad } from '../useLoad';

const REFRESH_MS = 15_000;

const COLOR: Partial<Record<OperationV2['status'], 'info' | 'success' | 'error' | 'warning' | 'default'>> = {
  running: 'info',
  queued: 'default',
  waiting_deps: 'default',
  completed: 'success',
  failed: 'error',
  canceled: 'warning',
};

function OpCard({ op }: { op: OperationV2 }) {
  const total = op.progress_total ?? 0;
  const pct = total > 0 ? Math.min(100, ((op.progress_current ?? 0) / total) * 100) : undefined;
  return (
    <Card variant="outlined">
      <CardContent>
        <Stack direction="row" spacing={1} sx={{ alignItems: 'center', mb: 0.5 }}>
          <Typography variant="subtitle1" sx={{ flex: 1, lineHeight: 1.3 }}>
            {op.display_name || op.def_id}
          </Typography>
          <Chip size="small" color={COLOR[op.status] ?? 'default'} label={op.status.replace(/_/g, ' ')} />
        </Stack>
        {op.status === 'running' && (
          <LinearProgress variant={pct === undefined ? 'indeterminate' : 'determinate'} value={pct} sx={{ my: 1 }} />
        )}
        {(op.progress_message || op.current_phase) && (
          <Typography variant="body2" color="text.secondary">
            {op.progress_message || op.current_phase}
          </Typography>
        )}
        {op.error_message && (
          <Typography variant="body2" color="error">
            {op.error_message}
          </Typography>
        )}
      </CardContent>
    </Card>
  );
}

export function MobileOps() {
  const { data, error, loading, reload } = useLoad(() => getOperationTimeline());
  useEffect(() => {
    const t = setInterval(reload, REFRESH_MS);
    return () => clearInterval(t);
  }, [reload]);
  const ops = sortOps(data ?? []);

  return (
    <Stack spacing={1.5}>
      <LoadFrame loading={loading} error={error} empty={ops.length === 0} emptyText="Nothing ran recently." onRetry={reload}>
        {ops.map((op) => (
          <OpCard key={op.id} op={op} />
        ))}
      </LoadFrame>
    </Stack>
  );
}
