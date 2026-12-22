// file: web/src/mobile/screens/MobileDedup.tsx
// guid: 54839963-34ef-43dd-b8fa-270b1922db12
//
// Pending book dedup pairs, one card per pair (components/inbox/PairCard), with
// the desktop lane's filters in a collapsed panel. The "all matching" bulk verbs
// are deliberately not offered on mobile. "Skip" hides a pair for the rest of
// the visit.

import { useState } from 'react';
import { Alert, Box, FormControlLabel, Stack, Switch, Typography } from '@mui/material';
import { getDedupCandidates } from '../../services/api';
import { PairCard } from '../../components/inbox/PairCard';
import { DEDUP_BANDS, DEDUP_LAYERS } from '../../components/review/lanes/useDupesLane';
import { LoadFrame } from '../components';
import { ChipChoice, FilterPanel, SearchBox } from '../FilterPanel';
import { activeCount, DUPES_DEFAULTS, DUPES_LAYER_LABELS, usePersistedFilters } from '../filters';
import { useLoad } from '../useLoad';

const PAGE = 20;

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
