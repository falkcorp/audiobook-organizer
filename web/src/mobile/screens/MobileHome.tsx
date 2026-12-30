// file: web/src/mobile/screens/MobileHome.tsx
// guid: f343cb27-a75a-4e31-b48d-3fb5c7e3079f
//
// A library search box (it opens Find books), then at-a-glance counts: books with a whole-book metadata match to apply (first:
// it is the screen used most), what is waiting for review (duplicates included),
// and what the server is running. Each card links to its tab. The reads are
// independent, so one failing does not blank the others.

import { useNavigate } from 'react-router';
import { Box, Button, Card, CardActionArea, CardContent, Stack, Typography } from '@mui/material';
import { BackupOverdueBanner } from '../../components/BackupOverdueBanner';
import { getOperationTimeline, getReviewCount, getReviewPage } from '../../services/api';
import { reviewBadgeCount, useReviewStore } from '../../stores/useReviewStore';
import { applyQueueParams } from '../applyQueue';
import { useLoad } from '../useLoad';
import { SearchBox } from '../FilterPanel';
import { MOBILE_BASE } from '../paths';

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
  const navigate = useNavigate();
  const apply = useLoad((signal) => getReviewPage(applyQueueParams([], [], 1), signal));
  const review = useLoad(() => getReviewCount());
  // The Review tab's queue, once it is counted; the held folder groups until then.
  const queue = useReviewStore((s) => (s.summary ? reviewBadgeCount(s) : undefined));
  const ops = useLoad(() => getOperationTimeline());

  const running = ops.data?.filter((o) => o.status === 'running' || o.status === 'queued').length;
  const failed = ops.data?.filter((o) => o.status === 'failed').length;

  return (
    <Stack spacing={1.5}>
      <BackupOverdueBanner settingsLink={false} />
      <SearchBox
        label="Find a book"
        placeholder="title, author, series"
        value=""
        commitOnEnterOnly
        onChange={(q) => q.trim() && navigate(`${MOBILE_BASE}/books?q=${encodeURIComponent(q.trim())}`)}
      />
      <Box sx={{ mt: -0.5 }}>
        <Button size="small" onClick={() => navigate(`${MOBILE_BASE}/books`)}>
          Browse the library and books that still need work
        </Button>
      </Box>
      <StatCard
        label="Metadata to apply"
        value={show(apply.data?.total_count, apply.error)}
        sub="whole-book matches, best first"
        to={`${MOBILE_BASE}/review/metadata`}
      />
      <StatCard
        label="Needs you"
        value={show(queue ?? review.data?.count, queue === undefined ? review.error : undefined)}
        sub={review.data?.needs_attention ? `${review.data.needs_attention} need attention` : undefined}
        to={`${MOBILE_BASE}/review`}
      />
      <StatCard
        label="Tasks running"
        value={show(running, ops.error)}
        sub={failed ? `${failed} failed recently` : undefined}
        to={`${MOBILE_BASE}/ops`}
      />
    </Stack>
  );
}
