// file: web/src/components/profile/ListeningSection.tsx
// guid: 0f7f3c1e-5f5b-4c6e-9f43-2c0a9f1b7d54

import { useState } from 'react';
import {
  Box,
  Button,
  CircularProgress,
  Link,
  Menu,
  MenuItem,
  Stack,
  Typography,
} from '@mui/material';
import { Download as DownloadIcon } from '@mui/icons-material';
import { Link as RouterLink } from 'react-router';
import { bookPath, pagePaths, withQuery } from '../../lib/pagePaths';
import {
  ALL_READ_STATUSES,
  getReadingStats,
  readingHistoryUrl,
  type ReadingCount,
  type ReadingStats,
} from '../../services/readingHistory';
import { FinishedBars } from './FinishedBars';
import { LoadError } from './LoadError';
import { ProfileSection } from './ProfileSection';
import { useLoaded } from './useLoaded';

const MONTHS_SHOWN = 12;
const YEARS_SHOWN = 10;

function monthDate(name: string): Date {
  const [y, m] = name.split('-').map(Number);
  return new Date(y, m - 1, 1);
}
const monthLong = (name: string) =>
  monthDate(name).toLocaleDateString(undefined, { month: 'long', year: 'numeric' });
const monthShort = (name: string) =>
  monthDate(name).toLocaleDateString(undefined, { month: 'narrow' });

function statusText(status: string, pct: number): string {
  if (status === 'finished') return 'Finished';
  return status === 'abandoned' ? `Stopped at ${pct}%` : `${pct}%`;
}

function DownloadHistory() {
  const [anchor, setAnchor] = useState<HTMLElement | null>(null);
  const item = (label: string, format: 'csv' | 'json', status: string) => (
    <MenuItem
      component="a"
      href={readingHistoryUrl({ format, status })}
      download
      onClick={() => setAnchor(null)}
    >
      {label}
    </MenuItem>
  );
  return (
    <>
      <Button size="small" startIcon={<DownloadIcon />} onClick={(e) => setAnchor(e.currentTarget)}>
        Download history
      </Button>
      <Menu anchorEl={anchor} open={anchor !== null} onClose={() => setAnchor(null)}>
        {item('Finished books (CSV)', 'csv', 'finished')}
        {item('All started books (CSV)', 'csv', ALL_READ_STATUSES)}
        {item('All started books (JSON)', 'json', ALL_READ_STATUSES)}
      </Menu>
    </>
  );
}

function Tile({ label, value, status }: { label: string; value: string; status?: string }) {
  return (
    <Box>
      <Typography variant="h4" component="div">
        {value}
      </Typography>
      {status ? (
        <Link
          component={RouterLink}
          to={withQuery(pagePaths.library, `search=read_status:${status}`)}
          variant="body2"
        >
          {label}
        </Link>
      ) : (
        <Typography variant="body2" color="text.secondary">
          {label}
        </Typography>
      )}
    </Box>
  );
}

function TopList({ title, counts }: { title: string; counts: ReadingCount[] }) {
  if (counts.length === 0) return null;
  return (
    <Box sx={{ minWidth: 0 }}>
      <Typography variant="subtitle2" gutterBottom>
        {title}
      </Typography>
      <Box component="ol" sx={{ m: 0, p: 0, listStyle: 'none' }}>
        {counts.slice(0, 5).map((c) => (
          <Stack
            component="li"
            key={c.name}
            direction="row"
            spacing={2}
            sx={{ justifyContent: 'space-between' }}
          >
            <Typography variant="body2" noWrap title={c.name}>
              {c.name}
            </Typography>
            <Typography variant="body2" color="text.secondary">
              {c.count}
            </Typography>
          </Stack>
        ))}
      </Box>
    </Box>
  );
}

/** What the numbers leave out, so a gap is not read as nothing. */
function gaps(s: ReadingStats): string[] {
  const n = (count: number, one: string, many: string) =>
    count > 0 ? [count === 1 ? one : `${count} ${many}`] : [];
  return [
    ...n(
      s.finished_elsewhere,
      '1 finished book was read outside this library.',
      'finished books were read outside this library.'
    ),
    ...n(
      s.undated,
      '1 finished book has no finish date, so it is not in the charts.',
      'finished books have no finish date, so they are not in the charts.'
    ),
    ...n(
      s.unknown_length,
      '1 book has no known length, so it adds no hours.',
      'books have no known length, so they add no hours.'
    ),
    ...n(
      s.missing_books,
      '1 book you listened to is no longer in the library.',
      'books you listened to are no longer in the library.'
    ),
    ...n(s.unreadable, '1 record could not be read.', 'records could not be read.'),
  ];
}

function Stats({ stats }: { stats: ReadingStats }) {
  const started = stats.finished + stats.in_progress + stats.abandoned;
  if (started === 0) {
    return (
      <Typography color="text.secondary">
        Nothing yet. Books you listen to or mark as read show up here.
      </Typography>
    );
  }
  const months = stats.by_month.slice(-MONTHS_SHOWN);
  const years = stats.by_year.slice(-YEARS_SHOWN);
  const notes = gaps(stats);
  return (
    <Stack spacing={3}>
      <Box
        sx={{
          display: 'grid',
          gridTemplateColumns: 'repeat(auto-fit, minmax(120px, 1fr))',
          gap: 2,
        }}
      >
        <Tile label="Finished" value={stats.finished.toLocaleString()} status="finished" />
        <Tile label="In progress" value={stats.in_progress.toLocaleString()} status="in_progress" />
        <Tile label="Abandoned" value={stats.abandoned.toLocaleString()} status="abandoned" />
        <Tile label="Hours heard" value={Math.round(stats.heard_seconds / 3600).toLocaleString()} />
      </Box>
      {months.length > 0 && (
        <Box
          sx={{
            display: 'grid',
            gridTemplateColumns: { xs: 'minmax(0, 1fr)', md: 'repeat(2, minmax(0, 1fr))' },
            gap: 3,
          }}
        >
          <FinishedBars
            title="Finished per month"
            counts={months}
            label={monthLong}
            tick={monthShort}
          />
          <FinishedBars title="Finished per year" counts={years} label={(y) => y} tick={(y) => y} />
        </Box>
      )}
      <Box
        sx={{
          display: 'grid',
          gridTemplateColumns: { xs: 'minmax(0, 1fr)', sm: 'repeat(3, minmax(0, 1fr))' },
          gap: 3,
        }}
      >
        <TopList title="Top authors" counts={stats.top_authors} />
        <TopList title="Top narrators" counts={stats.top_narrators} />
        <TopList title="Top series" counts={stats.top_series} />
      </Box>
      {stats.recent.length > 0 && (
        <Box>
          <Typography variant="subtitle2" gutterBottom>
            Recent activity
          </Typography>
          <Box component="ul" sx={{ m: 0, p: 0, listStyle: 'none' }}>
            {stats.recent.map((r, i) => (
              <Stack
                component="li"
                key={r.book_id ?? i}
                direction="row"
                spacing={2}
                sx={{ justifyContent: 'space-between', py: 0.5 }}
              >
                <Typography variant="body2" noWrap sx={{ minWidth: 0 }}>
                  {r.book_id ? (
                    <Link component={RouterLink} to={bookPath(r.book_id)}>
                      {r.title}
                    </Link>
                  ) : (
                    r.title
                  )}
                  {r.authors?.length ? ` · ${r.authors.join(', ')}` : ''}
                </Typography>
                <Typography variant="body2" color="text.secondary" sx={{ whiteSpace: 'nowrap' }}>
                  {statusText(r.status, r.progress_pct)}
                  {r.last_activity_at
                    ? ` · ${new Date(r.last_activity_at).toLocaleDateString()}`
                    : ''}
                </Typography>
              </Stack>
            ))}
          </Box>
        </Box>
      )}
      {notes.length > 0 && (
        <Typography variant="caption" color="text.secondary">
          {notes.join(' ')}
        </Typography>
      )}
    </Stack>
  );
}

export function ListeningSection() {
  const { data, error, reload } = useLoaded(getReadingStats);
  return (
    <ProfileSection title="Listening" action={<DownloadHistory />}>
      {error && <LoadError message={error} onRetry={reload} />}
      {!data && !error && <CircularProgress size={24} aria-label="Loading statistics" />}
      {data && <Stats stats={data} />}
    </ProfileSection>
  );
}
