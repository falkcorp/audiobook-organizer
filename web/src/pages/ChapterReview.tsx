// file: web/src/pages/ChapterReview.tsx
// guid: 5f57f331-321f-4176-bae4-c15899433472

import { useCallback, useEffect, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Chip,
  LinearProgress,
  Link,
  MenuItem,
  Paper,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TablePagination,
  TableRow,
  TableSortLabel,
  TextField,
  Tooltip,
  Typography,
} from '@mui/material';
import { Link as RouterLink, useSearchParams } from 'react-router';
import * as api from '../services/api';
import { applyOwnedParams, parseEnum, type UrlPatch } from '../hooks/useUrlState';
import { bookPath } from '../lib/pagePaths';
import { formatDuration } from '../utils/mediaFormat';

const PAGE_SIZE = 50;
const SEARCH_DELAY_MS = 300;

const REASONS: Record<api.ChapterReviewReason, { label: string; help: string }> = {
  synthesized: {
    label: 'One per file',
    help: 'No real chapters: the player shows one chapter for each audio file.',
  },
  fake_markers: {
    label: 'Not real chapters',
    help: 'The markers in the file are an even grid, broken or empty.',
  },
  single_chapter: { label: 'One long chapter', help: 'One chapter covers the whole book.' },
  needs_titles: {
    label: 'No titles',
    help: 'The chapters start in the right places but are only named "Track 03".',
  },
  coverage_mismatch: {
    label: 'Wrong length',
    help: 'The chapters stop well before the audio ends, or run past it.',
  },
  legacy_unverified: {
    label: 'Unknown source',
    help: 'Stored before the app recorded where chapters come from.',
  },
  refused: {
    label: 'Refused',
    help: 'Chapters were found but failed their check, so the book kept the ones it had.',
  },
};

const FILES = ['', 'single', 'multi'] as const;
const SORTS = ['title', 'duration', 'files'] as const;
type Sort = (typeof SORTS)[number];

/** "boundary_match_below_threshold" -> "boundary match below threshold". */
const words = (token: string) => token.replace(/[_:]+/g, ' ');

/**
 * The refused set as the checker measured it. Its shape belongs to the checker, so
 * each entry is listed with whatever fields it has.
 */
function refusedLines(payload: string): string[] {
  try {
    const { boundaries } = JSON.parse(payload) as { boundaries?: unknown };
    if (!Array.isArray(boundaries)) return [];
    return boundaries.map((b) =>
      b && typeof b === 'object'
        ? Object.entries(b)
            .map(
              ([k, v]) => `${words(k)}: ${typeof v === 'object' ? JSON.stringify(v) : String(v)}`
            )
            .join(', ')
        : String(b)
    );
  } catch {
    return [];
  }
}

function RefusalDetails({ row, onKept }: { row: api.ChapterReviewRow; onKept: () => void }) {
  const refusal = row.refusal!;
  const [lines, setLines] = useState<string[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    const ctrl = new AbortController();
    // No route reads one item. The search matches the item's book id.
    api
      .getReviewItems(
        { kind: 'chapters.refused', search: row.book_id, limit: 10 },
        { signal: ctrl.signal }
      )
      .then((page) => {
        const item = page.items.find((i) => i.id === refusal.review_item_id);
        setLines(item ? refusedLines(item.payload) : []);
      })
      .catch((e) => {
        if (!ctrl.signal.aborted) setError(e instanceof Error ? e.message : 'Failed to load');
      });
    return () => ctrl.abort();
  }, [row.book_id, refusal.review_item_id]);

  const keep = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.rejectReviewItem(refusal.review_item_id);
      onKept();
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to save');
      setBusy(false);
    }
  };

  return (
    <Stack spacing={1} sx={{ py: 1 }}>
      <Typography variant="body2">
        Found by: {words(refusal.attempted_source)}. Refused because: {words(refusal.reason)}.
      </Typography>
      {error && <Alert severity="error">{error}</Alert>}
      {lines === null && !error && <LinearProgress />}
      {lines?.length === 0 && (
        <Typography variant="body2" sx={{ color: 'text.secondary' }}>
          The refused chapters were not recorded.
        </Typography>
      )}
      {lines && lines.length > 0 && (
        <Box
          component="ol"
          sx={{ m: 0, pl: 3, maxHeight: 320, overflow: 'auto', typography: 'body2' }}
        >
          {lines.map((l, i) => (
            <li key={i}>{l}</li>
          ))}
        </Box>
      )}
      <Box>
        <Button size="small" variant="outlined" disabled={busy} onClick={() => void keep()}>
          Keep the current chapters
        </Button>
      </Box>
    </Stack>
  );
}

/**
 * Books whose chapters are missing or doubtful, and why. The address IS the state:
 * filters, sort and page are read from it on every render and written back to it.
 */
export default function ChapterReview() {
  const [params, setParams] = useSearchParams();
  const reason = api.CHAPTER_REVIEW_REASONS.find((r) => r === params.get('reason'));
  const files = parseEnum(params.get('files'), FILES, '');
  const search = params.get('q') ?? '';
  const sort: Sort = parseEnum(params.get('sort'), SORTS, 'title');
  const order = params.get('order') === 'desc' ? 'desc' : 'asc';
  const page = Math.max(1, Math.trunc(Number(params.get('page'))) || 1);

  const [data, setData] = useState<api.ChapterReviewPage | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [openId, setOpenId] = useState<string | null>(null);
  const [reloads, setReloads] = useState(0);

  // Any change but the page's own starts again from page 1.
  const change = useCallback(
    (patch: UrlPatch) =>
      setParams(
        (prev) =>
          applyOwnedParams(
            prev,
            { page: null, ...patch },
            { sort: 'title', order: 'asc', page: '1' }
          ),
        { replace: true }
      ),
    [setParams]
  );

  // The box is ahead of the address while typing; an outside change of `q` resets it.
  const [typed, setTyped] = useState({ text: search, from: search });
  if (typed.from !== search) setTyped({ text: search, from: search });
  useEffect(() => {
    if (typed.text.trim() === search) return;
    const t = setTimeout(() => {
      change({ q: typed.text.trim() });
    }, SEARCH_DELAY_MS);
    return () => clearTimeout(t);
  }, [typed.text, search, change]);

  useEffect(() => {
    const ctrl = new AbortController();
    setLoading(true);
    api
      .getChapterReview(
        {
          ...(reason ? { reason } : {}),
          ...(files ? { files } : {}),
          search,
          sort,
          order,
          limit: PAGE_SIZE,
          offset: (page - 1) * PAGE_SIZE,
        },
        ctrl.signal
      )
      .then((res) => {
        if (ctrl.signal.aborted) return;
        if (res.items.length === 0 && res.total > 0 && page > 1) {
          change({ page: String(Math.ceil(res.total / PAGE_SIZE)) });
          return;
        }
        setData(res);
        setError(null);
        setLoading(false);
      })
      .catch((e) => {
        if (ctrl.signal.aborted) return;
        setError(e instanceof Error ? e.message : 'Failed to load');
        setLoading(false);
      });
    return () => ctrl.abort();
  }, [reason, files, search, sort, order, page, reloads, change]);

  const sortHeader = (key: Sort, label: string, align?: 'right') => (
    <TableCell align={align} sortDirection={sort === key ? order : false}>
      <TableSortLabel
        active={sort === key}
        direction={sort === key ? order : 'asc'}
        onClick={() =>
          change({ sort: key, order: sort === key && order === 'asc' ? 'desc' : 'asc' })
        }
      >
        {label}
      </TableSortLabel>
    </TableCell>
  );

  return (
    <Stack spacing={2}>
      <Box>
        <Typography variant="h4" component="h1" gutterBottom>
          Chapters
        </Typography>
        <Typography variant="body2" sx={{ color: 'text.secondary' }}>
          Books whose chapters are missing or doubtful, and why.
        </Typography>
      </Box>

      <Stack direction="row" spacing={1} useFlexGap sx={{ flexWrap: 'wrap' }}>
        {api.CHAPTER_REVIEW_REASONS.map((r) => (
          <Tooltip key={r} describeChild title={REASONS[r].help}>
            <Chip
              label={`${REASONS[r].label} (${(data?.counts[r] ?? 0).toLocaleString()})`}
              color={r === reason ? 'primary' : 'default'}
              variant={r === reason ? 'filled' : 'outlined'}
              aria-pressed={r === reason}
              onClick={() => change({ reason: r === reason ? null : r })}
            />
          </Tooltip>
        ))}
      </Stack>

      <Stack direction={{ xs: 'column', sm: 'row' }} spacing={2}>
        <TextField
          size="small"
          label="Title or author"
          type="search"
          value={typed.text}
          onChange={(e) => setTyped({ text: e.target.value, from: search })}
          sx={{ minWidth: { sm: 280 } }}
        />
        <TextField
          select
          size="small"
          label="Files"
          value={files}
          onChange={(e) => change({ files: e.target.value })}
          slotProps={{ select: { displayEmpty: true }, inputLabel: { shrink: true } }}
          sx={{ minWidth: 160 }}
        >
          <MenuItem value="">Any</MenuItem>
          <MenuItem value="single">One file</MenuItem>
          <MenuItem value="multi">Several files</MenuItem>
        </TextField>
      </Stack>

      {error && (
        <Alert
          severity="error"
          action={
            <Button color="inherit" size="small" onClick={() => setReloads((n) => n + 1)}>
              Retry
            </Button>
          }
        >
          {error}
        </Alert>
      )}
      <Box sx={{ height: 4 }}>{loading && <LinearProgress aria-label="Loading chapters" />}</Box>

      {data && data.items.length === 0 && !loading && !error && (
        <Alert severity="info">
          {reason || files || search
            ? 'No books match these filters.'
            : 'No books need a look at their chapters.'}
        </Alert>
      )}

      {data && data.items.length > 0 && (
        <TableContainer component={Paper}>
          <Table size="small">
            <TableHead>
              <TableRow>
                {sortHeader('title', 'Book')}
                <TableCell>Why</TableCell>
                <TableCell align="right">Chapters</TableCell>
                {sortHeader('files', 'Files', 'right')}
                {sortHeader('duration', 'Length', 'right')}
              </TableRow>
            </TableHead>
            <TableBody>
              {data.items.map((row) => [
                <TableRow key={row.book_id} hover>
                  <TableCell>
                    <Link component={RouterLink} to={bookPath(row.book_id)}>
                      {row.title || 'Untitled'}
                    </Link>
                    {row.author && (
                      <Typography variant="body2" sx={{ color: 'text.secondary' }}>
                        {row.author}
                      </Typography>
                    )}
                  </TableCell>
                  <TableCell>
                    <Stack direction="row" spacing={0.5} useFlexGap sx={{ flexWrap: 'wrap' }}>
                      {row.reasons.map((r) =>
                        r === 'refused' && row.refusal ? (
                          <Chip
                            key={r}
                            size="small"
                            color="warning"
                            label={REASONS.refused.label}
                            aria-label={`Refused chapters of ${row.title}`}
                            aria-expanded={openId === row.book_id}
                            onClick={() => setOpenId(openId === row.book_id ? null : row.book_id)}
                          />
                        ) : (
                          <Tooltip key={r} describeChild title={REASONS[r]?.help ?? ''}>
                            <Chip size="small" label={REASONS[r]?.label ?? words(r)} />
                          </Tooltip>
                        )
                      )}
                    </Stack>
                    {row.reasons.includes('coverage_mismatch') && (
                      <Typography variant="caption" sx={{ color: 'text.secondary' }}>
                        Chapters end at {formatDuration(row.stored_end_sec)} of{' '}
                        {formatDuration(row.duration_sec)}
                      </Typography>
                    )}
                  </TableCell>
                  <TableCell align="right">{row.stored_chapter_count || '—'}</TableCell>
                  <TableCell align="right">{row.file_count.toLocaleString()}</TableCell>
                  <TableCell align="right">
                    {row.duration_sec ? formatDuration(row.duration_sec) : '—'}
                  </TableCell>
                </TableRow>,
                openId === row.book_id && row.refusal && (
                  <TableRow key={`${row.book_id}-refusal`}>
                    <TableCell colSpan={5}>
                      <RefusalDetails
                        row={row}
                        onKept={() => {
                          setOpenId(null);
                          setReloads((n) => n + 1);
                        }}
                      />
                    </TableCell>
                  </TableRow>
                ),
              ])}
            </TableBody>
          </Table>
          <TablePagination
            component="div"
            count={data.total}
            page={Math.min(page - 1, Math.max(0, Math.ceil(data.total / PAGE_SIZE) - 1))}
            onPageChange={(_, p) => change({ page: String(p + 1) })}
            rowsPerPage={PAGE_SIZE}
            rowsPerPageOptions={[PAGE_SIZE]}
          />
        </TableContainer>
      )}
    </Stack>
  );
}
