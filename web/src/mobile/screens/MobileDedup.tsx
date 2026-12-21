// file: web/src/mobile/screens/MobileDedup.tsx
// guid: 54839963-34ef-43dd-b8fa-270b1922db12
//
// Pending book dedup pairs, one card per pair with both books side by side
// (stacked on a phone). "Keep A" / "Keep B" link the pair into one version
// group with that book as primary (POST /dedup/candidates/:id/link with
// keep_id); "Not dupes" rejects the pair. Linking is confirmed first. The
// "all matching" bulk verbs are deliberately not offered on mobile. The
// server's keep pick (chapters first, keep_choice.go) is starred with its
// reason, and "Skip" hides a pair for the rest of the visit.

import { useState } from 'react';
import { useNavigate } from 'react-router';
import {
  Alert,
  Box,
  Button,
  Card,
  CardActions,
  CardContent,
  Chip,
  Divider,
  FormControlLabel,
  Stack,
  Switch,
  Typography,
} from '@mui/material';
import {
  getDedupCandidates,
  rejectDedupCandidate,
  type Book,
  type DedupCandidate,
  type DedupKeepSideFacts,
} from '../../services/api';
import { mergePairAndWait } from '../../utils/mergeJobOutcome';
import { formatDuration } from '../../utils/mediaFormat';
import { pairReason } from '../../components/review/evidence/pairReason';
import { PairWhy } from '../../components/review/evidence/PairWhy';
import { ConfirmDialog, LoadFrame } from '../components';
import { ChipChoice, FilterPanel, SearchBox } from '../FilterPanel';
import { activeCount, DUPES_DEFAULTS, DUPES_LAYER_LABELS, usePersistedFilters } from '../filters';
import { DEDUP_BANDS, DEDUP_LAYERS } from '../../components/review/lanes/useDupesLane';
import { errorText, useLoad } from '../useLoad';
import { MOBILE_BASE } from '../paths';

const PAGE = 20;

function Side(props: {
  label: string;
  id: string;
  book?: Book | null;
  recommended?: boolean;
  facts?: DedupKeepSideFacts;
}) {
  const navigate = useNavigate();
  const { label, id, book, recommended, facts } = props;
  return (
    <Box
      role="button"
      tabIndex={0}
      onClick={() => navigate(`${MOBILE_BASE}/book/${encodeURIComponent(id)}`)}
      sx={{ cursor: 'pointer', py: 0.5 }}
    >
      <Typography variant="overline" color={recommended ? 'primary' : 'text.secondary'}>
        {label}
        {recommended ? ' ★ keep' : ''}
      </Typography>
      {facts && (
        <Typography
          variant="body2"
          color={facts.content === 'm4b_with_chapters' ? 'success.main' : 'text.secondary'}
        >
          {facts.summary}
          {facts.in_library ? '' : ' · not in library'}
        </Typography>
      )}
      <Typography variant="subtitle1" sx={{ lineHeight: 1.3 }}>
        {book?.title ?? id}
      </Typography>
      <Typography variant="body2" color="text.secondary">
        {[
          book?.author_name,
          book?.narrator,
          book?.duration ? formatDuration(book.duration) : undefined,
          book?.format,
        ]
          .filter(Boolean)
          .join(' · ')}
      </Typography>
      {book?.file_path && (
        <Typography variant="caption" color="text.secondary" sx={{ wordBreak: 'break-all' }}>
          {book.file_path}
        </Typography>
      )}
    </Box>
  );
}

function PairCard(props: {
  c: DedupCandidate;
  onDone: (m: string) => void;
  onError: (m: string) => void;
  onSkip: () => void;
}) {
  const { c, onDone, onError, onSkip } = props;
  const pick = c.keep?.held ? undefined : c.keep?.side;
  const [busy, setBusy] = useState(false);
  const [keep, setKeep] = useState<'a' | 'b'>();

  const run = async (fn: () => Promise<void>, msg: string) => {
    setBusy(true);
    try {
      await fn();
      onDone(msg);
    } catch (e) {
      onError(errorText(e));
    } finally {
      setBusy(false);
    }
  };
  const keepId = keep === 'a' ? c.entity_a_id : c.entity_b_id;
  const keepTitle = (keep === 'a' ? c.book_a?.title : c.book_b?.title) ?? keepId;

  return (
    <Card variant="outlined">
      <CardContent sx={{ pb: 1 }}>
        <Stack direction="row" spacing={1} sx={{ mb: 1 }}>
          <Chip size="small" label={pairReason(c)} />
          {c.band && <Chip size="small" variant="outlined" label={c.band} />}
          {c.layer !== 'exact' && c.similarity != null && (
            <Chip size="small" variant="outlined" label={`${Math.round(c.similarity * 100)}%`} />
          )}
        </Stack>
        <Side label="A" id={c.entity_a_id} book={c.book_a} recommended={pick === 'a'} facts={c.keep?.a} />
        <Divider sx={{ my: 1 }} />
        <Side label="B" id={c.entity_b_id} book={c.book_b} recommended={pick === 'b'} facts={c.keep?.b} />
        <PairWhy candidate={c} />
        {c.keep?.why && (
          <Typography variant="body2" color={c.keep.held ? 'warning.main' : 'text.secondary'} sx={{ mt: 0.5 }}>
            {c.keep.why}
          </Typography>
        )}
      </CardContent>
      <CardActions sx={{ flexWrap: 'wrap', gap: 1 }}>
        <Button variant="contained" disabled={busy} onClick={() => setKeep('a')}>
          Keep A
        </Button>
        <Button variant="contained" disabled={busy} onClick={() => setKeep('b')}>
          Keep B
        </Button>
        <Button
          disabled={busy}
          onClick={() => void run(() => rejectDedupCandidate(c.id), 'Marked not duplicates')}
        >
          Not dupes
        </Button>
        <Button disabled={busy} color="inherit" onClick={onSkip}>
          Skip
        </Button>
      </CardActions>
      <ConfirmDialog
        open={keep !== undefined}
        title="Link as versions?"
        body={`Both books become one version group with "${keepTitle}" as the primary. There is no one-tap undo.`}
        confirmLabel="Link"
        onClose={() => setKeep(undefined)}
        onConfirm={() => {
          setKeep(undefined);
          void run(async () => {
            await mergePairAndWait(c.id, keepId);
          }, 'Linked');
        }}
      />
    </Card>
  );
}

export function MobileDedup() {
  const [filters, setFilters, resetFilters] = usePersistedFilters('dupes', DUPES_DEFAULTS);
  const active = activeCount(filters, DUPES_DEFAULTS);
  // Pairs skipped for this visit: hidden, and the page asks for that many more
  // so a full page of undecided pairs still shows.
  const [skipped, setSkipped] = useState<number[]>([]);
  const { data, error, loading, reload } = useLoad(
    (signal) =>
      getDedupCandidates(
        {
          entity_type: 'book',
          status: 'pending',
          include_books: true,
          include_breakdown: true,
          limit: PAGE + skipped.length,
          q: filters.q,
          band: filters.band || undefined,
          layer: filters.layer || undefined,
          both_unmatched: filters.bothUnmatched || undefined,
        },
        { signal }
      ),
    [filters.q, filters.band, filters.layer, filters.bothUnmatched, skipped.length]
  );
  const [note, setNote] = useState<{ ok: boolean; text: string }>();
  const rows = (data?.candidates ?? []).filter((c) => !skipped.includes(c.id));

  return (
    <Stack spacing={1.5}>
      <FilterPanel active={active} onReset={resetFilters}>
        <SearchBox label="Search titles, authors, paths" value={filters.q} onChange={(q) => setFilters({ q })} />
        <ChipChoice
          label="Confidence"
          value={filters.band}
          options={DEDUP_BANDS.map((b) => ({ value: b, label: b.charAt(0) + b.slice(1).toLowerCase() }))}
          onChange={(band) => setFilters({ band })}
        />
        <ChipChoice
          label="Found by"
          value={filters.layer}
          options={DEDUP_LAYERS.map((l) => ({ value: l, label: DUPES_LAYER_LABELS[l] }))}
          onChange={(layer) => setFilters({ layer })}
        />
        <FormControlLabel
          control={
            <Switch
              size="small"
              checked={filters.bothUnmatched}
              onChange={(e) => setFilters({ bothUnmatched: e.target.checked })}
            />
          }
          label={<Typography variant="body2">Both unmatched (neither book has metadata)</Typography>}
        />
      </FilterPanel>
      {note && (
        <Alert severity={note.ok ? 'success' : 'error'} onClose={() => setNote(undefined)}>
          {note.text}
        </Alert>
      )}
      {data && (
        <Typography variant="body2" color="text.secondary">
          {data.total.toLocaleString()} pending{active ? ' matching' : ''}{data.total > rows.length ? `, showing ${rows.length}` : ''}
          {skipped.length > 0 && (
            <>
              {' · '}
              <Box
                component="span"
                role="button"
                tabIndex={0}
                sx={{ cursor: 'pointer', textDecoration: 'underline' }}
                onClick={() => setSkipped([])}
              >
                {skipped.length} skipped, show again
              </Box>
            </>
          )}
        </Typography>
      )}
      <LoadFrame
        loading={loading}
        error={error}
        empty={rows.length === 0}
        emptyText={active ? 'No pending pairs match these filters.' : 'No pending pairs.'}
        onRetry={reload}
      >
        {rows.map((c) => (
          <PairCard
            key={c.id}
            c={c}
            onDone={(text) => {
              setNote({ ok: true, text });
              reload();
            }}
            onError={(text) => setNote({ ok: false, text })}
            onSkip={() => setSkipped((s) => [...s, c.id])}
          />
        ))}
      </LoadFrame>
    </Stack>
  );
}
