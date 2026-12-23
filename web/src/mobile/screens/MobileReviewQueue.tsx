// file: web/src/mobile/screens/MobileReviewQueue.tsx
// guid: 4fc5ac9f-392f-4f63-b6a9-e87e412018d6
//
// Every held folder group as a stack of cards (components/inbox/RegroupCard):
// the full view behind the review queue's Folder groups section. The filters
// (kind and a text search) are the desktop Regroup lane's, in a collapsed panel
// above the list. Bulk actions stay desktop-only.

import { useState } from 'react';
import { Box, Stack, Typography } from '@mui/material';
import { getReviewActionCounts, getReviewCount, getReviewItems } from '../../services/api';
import { NoteBar, type Note } from '../../components/inbox/NoteBar';
import { RegroupCard } from '../../components/inbox/RegroupCard';
import { SuggestionChips } from '../../components/inbox/SuggestionChips';
import { labelForKind } from '../../lib/reviewKinds';
import { LoadFrame } from '../components';
import { ChipChoice, FilterPanel, SearchBox } from '../FilterPanel';
import { activeCount, REVIEW_DEFAULTS, usePersistedFilters } from '../filters';
import { useLoad } from '../useLoad';

const PAGE = 25;

export function MobileReviewQueue() {
  const [filters, setFilters, resetFilters] = usePersistedFilters('review', REVIEW_DEFAULTS);
  // Holds skipped for this visit: hidden, and the page asks for that many more
  // so a full page of undecided holds still shows.
  const [skipped, setSkipped] = useState<string[]>([]);
  const { data, error, loading, reload } = useLoad(
    (signal) =>
      getReviewItems(
        { limit: PAGE + skipped.length, kind: filters.kind || undefined, action: filters.action, search: filters.q },
        { signal }
      ),
    [filters.kind, filters.action, filters.q, skipped.length]
  );
  // The kind chips and their counts come from the all-kinds count, not from
  // the list: a kind-filtered list's total is that kind's alone.
  const counts = useLoad(() => getReviewCount());
  const actions = useLoad(async (signal) => getReviewActionCounts(signal));
  const [note, setNote] = useState<Note>();
  const items = (data?.items ?? []).filter((it) => !skipped.includes(it.id));
  const kinds = Object.entries(counts.data?.by_kind ?? {})
    .filter(([k, n]) => n > 0 || k === filters.kind)
    .sort((a, b) => b[1] - a[1]);

  return (
    <Stack spacing={1.5}>
      <FilterPanel active={activeCount(filters, REVIEW_DEFAULTS)} onReset={resetFilters}>
        <ChipChoice
          label="Kind"
          value={filters.kind}
          options={kinds.map(([k, n]) => ({ value: k, label: `${labelForKind(k)} (${n.toLocaleString()})` }))}
          onChange={(kind) => setFilters({ kind })}
        />
        <SearchBox
          label="Search folders and files"
          value={filters.q}
          onChange={(q) => setFilters({ q })}
        />
      </FilterPanel>
      <SuggestionChips counts={actions.data} value={filters.action} onChange={(action) => setFilters({ action })} />
      <NoteBar note={note} onClose={() => setNote(undefined)} />
      {data && (
        <Typography variant="body2" color="text.secondary">
          {data.total.toLocaleString()} pending{activeCount(filters, REVIEW_DEFAULTS) ? ' matching' : ''}
          {data.total > items.length ? `, showing ${items.length}` : ''}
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
        empty={items.length === 0}
        emptyText={activeCount(filters, REVIEW_DEFAULTS) ? 'Nothing matches these filters.' : 'Queue is clear.'}
        onRetry={reload}
      >
        {items.map((item) => (
          <RegroupCard
            key={`${item.id}-${item.updated_at}`}
            item={item}
            onDone={(text) => {
              setNote({ ok: true, text });
              reload();
              counts.reload();
              actions.reload();
            }}
            onError={(text) => setNote({ ok: false, text })}
            onSkip={() => setSkipped((s) => [...s, item.id])}
          />
        ))}
      </LoadFrame>
    </Stack>
  );
}
