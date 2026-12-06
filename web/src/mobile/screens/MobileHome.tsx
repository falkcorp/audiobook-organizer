// file: web/src/mobile/screens/MobileHome.tsx
// version: 1.0.0
// guid: f343cb27-a75a-4e31-b48d-3fb5c7e3079f
// last-edited: 2026-12-06
//
// At-a-glance counts: what is waiting for review, how many dedup pairs are
// pending, and what the server is running. Each card links to its tab. The
// three reads are independent, so one failing does not blank the others.

import { useNavigate } from 'react-router';
import { Card, CardActionArea, CardContent, Stack, Typography } from '@mui/material';
import { getDedupStats, getOperationTimeline, getReviewCount } from '../../services/api';
import { useLoad } from '../useLoad';

function StatCard(props: { label: string; value: string; sub?: string; to: string }) {
  const navigate = useNavigate();
  return (
    <Card variant="outlined">
      <CardActionArea onClick={() => navigate(props.to)}>
        <CardContent>
          <Typography variant="overline" color="text.secondary">
            {props.label}
          </Typography>
          <Typography variant="h4" component="p">
            {props.value}
          </Typography>
          {props.sub && (
            <Typography variant="body2" color="text.secondary">
              {props.sub}
            </Typography>
          )}
        </CardContent>
      </CardActionArea>
    </Card>
  );
}

const show = (n: number | undefined, err?: string) => (err ? '!' : n === undefined ? '…' : String(n));

export function MobileHome() {
  const review = useLoad(() => getReviewCount());
  const dedup = useLoad(() => getDedupStats());
  const ops = useLoad(() => getOperationTimeline());

  const pendingPairs = dedup.data?.stats
    .filter((s) => s.status === 'pending' && s.entity_type === 'book')
    .reduce((sum, s) => sum + s.count, 0);
  const running = ops.data?.filter((o) => o.status === 'running' || o.status === 'queued').length;
  const failed = ops.data?.filter((o) => o.status === 'failed').length;

  return (
    <Stack spacing={1.5}>
      <StatCard
        label="Review queue"
        value={show(review.data?.count, review.error)}
        sub={review.data?.needs_attention ? `${review.data.needs_attention} need attention` : undefined}
        to="/m/review"
      />
      <StatCard label="Duplicate pairs" value={show(pendingPairs, dedup.error)} sub="pending, books" to="/m/dupes" />
      <StatCard
        label="Tasks running"
        value={show(running, ops.error)}
        sub={failed ? `${failed} failed recently` : undefined}
        to="/m/ops"
      />
    </Stack>
  );
}
