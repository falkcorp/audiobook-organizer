// file: web/src/mobile/screens/MobileApply.tsx
// guid: 24785184-5f0a-4b92-8d86-295ffe192d8b
//
// The phone's metadata queue: one book at a time, its current values beside
// the best cached match, and Apply / Skip / No match. It reads the same
// review query as the desktop Review > Metadata lane (whole-book matches only,
// see applyQueueParams) and applies the way that lane's row Apply does: one
// book per request with a 'row' pin of the candidate on screen, so the server
// refuses it as stale if the match changed, and the apply gate still judges
// it. The apply runs as a background job; the screen moves on at once and
// reports each book's outcome (applied, or the gate's reason) when it lands.

import { useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router';
import {
  Alert,
  Box,
  Button,
  Card,
  CardActions,
  CardContent,
  Chip,
  FormControlLabel,
  MenuItem,
  Slider,
  Stack,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableRow,
  TextField,
  Typography,
} from '@mui/material';
import {
  batchApplyFromCache,
  getBookOutcomes,
  getReviewPage,
  markNoMatch,
  pollOperationV2,
  undoLastApply,
  type CandidateResult,
} from '../../services/api';
import { pinOfCandidate } from '../../lib/candidatePin';
import { applyQueueParams, compareRows, isApplicable, refusalText } from '../applyQueue';
import { MatchWhy } from '../../components/review/evidence/MatchWhy';
import { CoverThumb, LoadFrame } from '../components';
import { ChipChoice, FilterPanel, SearchBox } from '../FilterPanel';
import { activeCount, APPLY_DEFAULTS, APPLY_PROVIDERS, usePersistedFilters, type ApplyFilters } from '../filters';
import { errorText, useLoad } from '../useLoad';
import { MOBILE_BASE } from '../paths';

const PAGE = 15;

interface Result {
  id: string;
  title: string;
  state: 'running' | 'applied' | 'refused' | 'unknown' | 'error' | 'undone';
  text?: string;
}

// The book's current cover beside the match's, each tappable to view full
// screen, so the owner can judge which is better before applying. Shows
// nothing when neither side has a cover.
function CoverPair(props: { now?: string; match?: string; title: string }) {
  const { now, match, title } = props;
  if (!now && !match) return null;
  const side = (label: string, src: string | undefined, alt: string) => (
    <Stack spacing={0.25} sx={{ alignItems: 'center', flexShrink: 0 }}>
      {src ? (
        <CoverThumb src={src} label={alt} sx={COVER_SX} />
      ) : (
        <Box sx={{ ...COVER_SX, bgcolor: 'action.hover', display: 'flex', alignItems: 'center', justifyContent: 'center' }}>
          <Typography variant="caption" color="text.secondary">
            none
          </Typography>
        </Box>
      )}
      <Typography variant="caption" color="text.secondary">
        {label}
      </Typography>
    </Stack>
  );
  return (
    <Stack direction="row" spacing={1} sx={{ flexShrink: 0 }}>
      {side('Now', now, `Current cover of ${title}`)}
      {side('Match', match, `Match cover of ${title}`)}
    </Stack>
  );
}

const COVER_SX = { width: 72, height: 72, objectFit: 'cover', borderRadius: 1 } as const;

function CompareTable({ row }: { row: CandidateResult }) {
  return (
    <Table size="small" sx={{ '& td': { px: 0.5, py: 0.5, verticalAlign: 'top', wordBreak: 'break-word' } }}>
      <TableBody>
        <TableRow>
          <TableCell sx={{ width: 72 }} />
          <TableCell>
            <Typography variant="caption" color="text.secondary">
              Now
            </Typography>
          </TableCell>
          <TableCell>
            <Typography variant="caption" color="text.secondary">
              Match
            </Typography>
          </TableCell>
        </TableRow>
        {compareRows(row).map((r) => (
          <TableRow key={r.label}>
            <TableCell>
              <Typography variant="caption" color="text.secondary">
                {r.label}
              </Typography>
            </TableCell>
            <TableCell>
              <Typography variant="body2" color={r.current ? 'text.primary' : 'text.disabled'}>
                {r.current || '—'}
              </Typography>
            </TableCell>
            <TableCell>
              <Typography
                variant="body2"
                sx={{ fontWeight: r.changed ? 600 : 400 }}
                color={r.changed ? 'primary.main' : r.candidate ? 'text.primary' : 'text.disabled'}
              >
                {r.candidate || '—'}
              </Typography>
            </TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}

const SWITCHES: Array<{ key: keyof ApplyFilters; label: string; help: string }> = [
  {
    key: 'hideRuntime',
    label: 'Hide runtime differences',
    help: "Leave out matches whose length disagrees with the book's (a chapter or fragment); the apply gate refuses them.",
  },
  { key: 'hideMultiBook', label: 'Hide multi-book matches', help: 'Leave out books that share a match with another book.' },
  { key: 'matchLanguage', label: 'Match language', help: 'Books without a language set still show every match.' },
  { key: 'hasTranscription', label: 'Has transcription', help: 'Only books with Whisper intro data.' },
  { key: 'transcriptionMatched', label: 'Transcription matched', help: 'Only books whose score was raised by the transcription.' },
  {
    key: 'transcriptionRuntimeFlagged',
    label: 'Transcription needs runtime check',
    help: "Only books whose transcription match the runtime didn't confirm.",
  },
];

/** The desktop Metadata rail's filters, in the phone's collapsed panel. */
function ApplyFilterPanel(props: { f: ApplyFilters; set: (p: Partial<ApplyFilters>) => void; reset: () => void }) {
  const { f, set, reset } = props;
  return (
    <FilterPanel active={activeCount(f, APPLY_DEFAULTS)} onReset={reset}>
      <SearchBox label="Title filter" placeholder="text, a*, /regex/" value={f.q} onChange={(q) => set({ q })} />
      <ChipChoice
        label="Provider"
        value={f.source}
        options={APPLY_PROVIDERS.map((p) => ({ value: p.id, label: p.label }))}
        onChange={(source) => set({ source })}
      />
      <Box sx={{ px: 1 }}>
        <Typography variant="caption" color="text.secondary">
          Min match score: {f.minScore}
        </Typography>
        <Slider
          size="small"
          min={0}
          max={300}
          step={10}
          value={f.minScore}
          onChange={(_, v) => set({ minScore: v as number })}
          aria-label="Minimum match score"
        />
      </Box>
      <TextField
        select
        size="small"
        label="Order"
        value={f.sort}
        onChange={(e) => set({ sort: e.target.value as ApplyFilters['sort'] })}
      >
        <MenuItem value="confidence">Best match first</MenuItem>
        <MenuItem value="title">Title A–Z</MenuItem>
      </TextField>
      <Stack spacing={0.5}>
        {SWITCHES.map((s) => (
          <Box key={s.key}>
            <FormControlLabel
              control={
                <Switch
                  size="small"
                  checked={Boolean(f[s.key])}
                  onChange={(e) => set({ [s.key]: e.target.checked })}
                  slotProps={{ input: { 'aria-label': s.label } }}
                />
              }
              label={<Typography variant="body2">{s.label}</Typography>}
            />
            <Typography variant="caption" color="text.secondary" sx={{ display: 'block', ml: 5.5, mt: -0.5 }}>
              {s.help}
            </Typography>
          </Box>
        ))}
      </Stack>
    </FilterPanel>
  );
}

export function MobileApply() {
  const navigate = useNavigate();
  const [skipped, setSkipped] = useState<string[]>([]);
  const [applying, setApplying] = useState<string[]>([]);
  const [results, setResults] = useState<Result[]>([]);
  const [note, setNote] = useState<string>();
  const [busy, setBusy] = useState(false);
  const alive = useRef(new AbortController());
  useEffect(() => {
    const ctrl = new AbortController();
    alive.current = ctrl;
    return () => ctrl.abort();
  }, []);

  const [filters, setFilters, resetFilters] = usePersistedFilters('apply', APPLY_DEFAULTS);
  const page = useLoad(
    (signal) => getReviewPage(applyQueueParams(skipped, applying, PAGE, filters), signal),
    [skipped.join(','), applying.join(','), JSON.stringify(filters)]
  );
  const filtered = activeCount(filters, APPLY_DEFAULTS) > 0;
  const gone = new Set([...skipped, ...applying]);
  const rows = (page.data?.results ?? []).filter((r) => isApplicable(r) && !gone.has(r.book.id));
  const row = rows[0];
  const left = page.data ? Math.max(0, page.data.total_count) : undefined;

  const setResult = (id: string, patch: Partial<Result>) =>
    setResults((rs) => rs.map((r) => (r.id === id ? { ...r, ...patch } : r)));

  const follow = async (id: string, opId: string, since: string) => {
    const signal = alive.current.signal;
    try {
      const op = await pollOperationV2(opId, undefined, 1500, { signal });
      const outcomes = await getBookOutcomes(id, 'candidate_apply');
      const o = outcomes.latest.candidate_apply;
      if (o && o.at >= since) {
        setResult(id, o.result === 'ok' ? { state: 'applied' } : { state: 'refused', text: refusalText(o) });
      } else if (op.status !== 'completed') {
        setResult(id, { state: 'error', text: op.error_message || `job ${op.status}` });
      } else {
        setResult(id, { state: 'unknown', text: 'finished with no change recorded' });
      }
    } catch (e) {
      if (!signal.aborted) setResult(id, { state: 'error', text: errorText(e) });
    }
  };

  const apply = async (r: CandidateResult) => {
    if (!r.candidate || !r.candidate_hash) return;
    const id = r.book.id;
    setBusy(true);
    setNote(undefined);
    const since = new Date(Date.now() - 5000).toISOString();
    try {
      const pin = pinOfCandidate(r.candidate, r.candidate_hash, 'row');
      const d = await batchApplyFromCache([id], undefined, { [id]: pin });
      setApplying((a) => [...a, id]);
      setResults((rs) => [{ id, title: r.candidate?.title || r.book.title, state: 'running' as const }, ...rs].slice(0, 20));
      void follow(id, d.op_id, since);
    } catch (e) {
      setNote(errorText(e));
    } finally {
      setBusy(false);
    }
  };

  const skip = (id: string) => setSkipped((s) => [...s, id]);

  const noMatch = async (id: string) => {
    setBusy(true);
    setNote(undefined);
    try {
      await markNoMatch(id);
      skip(id);
    } catch (e) {
      setNote(errorText(e));
    } finally {
      setBusy(false);
    }
  };

  const undo = async (id: string) => {
    try {
      await undoLastApply(id);
      setResult(id, { state: 'undone', text: undefined });
    } catch (e) {
      setResult(id, { state: 'error', text: `undo failed: ${errorText(e)}` });
    }
  };

  return (
    <Stack spacing={1.5}>
      <ApplyFilterPanel f={filters} set={setFilters} reset={resetFilters} />
      {note && (
        <Alert severity="error" onClose={() => setNote(undefined)}>
          {note}
        </Alert>
      )}
      {left !== undefined && (
        <Typography variant="body2" color="text.secondary">
          {filtered
            ? `${left.toLocaleString()} books match these filters`
            : `${left.toLocaleString()} books with a whole-book match, best first`}
        </Typography>
      )}

      <LoadFrame
        loading={page.loading}
        error={page.error}
        empty={!row}
        emptyText={page.data ? (filtered ? 'Nothing left that matches these filters.' : 'Nothing left to apply.') : undefined}
        onRetry={page.reload}
      >
        {row?.candidate && (
          <Card variant="outlined" key={row.book.id}>
            <CardContent sx={{ pb: 1 }}>
              <Stack direction="row" spacing={1.5} sx={{ mb: 1 }}>
                <CoverPair
                  now={row.book.cover_url}
                  match={row.candidate.cover_url}
                  title={row.candidate.title || row.book.title}
                />
                <Box sx={{ minWidth: 0 }}>
                  <Stack direction="row" spacing={0.5} sx={{ flexWrap: 'wrap', rowGap: 0.5 }}>
                    <Chip size="small" label={row.candidate.source} />
                    <Chip size="small" variant="outlined" label={`score ${Math.round(row.candidate.score * 100)}`} />
                    {row.stale && <Chip size="small" color="warning" variant="outlined" label="old match" />}
                    {row.book.runtime_status === 'partial' && (
                      <Chip size="small" color="warning" variant="outlined" label="length partly known" />
                    )}
                  </Stack>
                  <Button
                    size="small"
                    sx={{ mt: 0.5, px: 0.5, minWidth: 0 }}
                    onClick={() => navigate(`${MOBILE_BASE}/book/${encodeURIComponent(row.book.id)}`)}
                  >
                    Book details
                  </Button>
                </Box>
              </Stack>
              <CompareTable row={row} />
              <MatchWhy row={row} />
              <Typography variant="caption" color="text.secondary" sx={{ display: 'block', mt: 1, wordBreak: 'break-all' }}>
                {row.book.file_path}
              </Typography>
            </CardContent>
            <CardActions sx={{ flexWrap: 'wrap', gap: 1, '& > :not(style) ~ :not(style)': { ml: 0 } }}>
              <Button variant="contained" size="large" disabled={busy} onClick={() => void apply(row)} sx={{ flex: 1 }}>
                Apply
              </Button>
              <Button variant="outlined" size="large" disabled={busy} onClick={() => skip(row.book.id)} sx={{ flex: 1 }}>
                Skip
              </Button>
              <Button size="small" disabled={busy} onClick={() => void noMatch(row.book.id)}>
                No match
              </Button>
              <Button
                size="small"
                sx={{ ml: 'auto' }}
                onClick={() => navigate(`${MOBILE_BASE}/book/${encodeURIComponent(row.book.id)}?search=1`)}
              >
                Other matches
              </Button>
            </CardActions>
          </Card>
        )}
      </LoadFrame>

      {results.length > 0 && (
        <Stack spacing={0.75}>
          <Typography variant="overline" color="text.secondary">
            This session
          </Typography>
          {results.map((r) => (
            <Alert
              key={r.id}
              severity={
                r.state === 'applied' ? 'success' : r.state === 'running' || r.state === 'undone' ? 'info' : 'warning'
              }
              action={
                r.state === 'applied' ? (
                  <Button
                    color="inherit"
                    size="small"
                    onClick={(e) => {
                      e.stopPropagation();
                      void undo(r.id);
                    }}
                  >
                    Undo
                  </Button>
                ) : undefined
              }
              onClick={() => navigate(`${MOBILE_BASE}/book/${encodeURIComponent(r.id)}`)}
              sx={{ cursor: 'pointer' }}
            >
              <strong>{r.title}</strong>
              {' — '}
              {r.state === 'running'
                ? 'applying…'
                : r.state === 'applied'
                  ? 'applied'
                  : r.state === 'undone'
                    ? 'undone'
                    : `not applied: ${r.text ?? ''}`}
            </Alert>
          ))}
        </Stack>
      )}
    </Stack>
  );
}
