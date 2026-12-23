// file: web/src/mobile/screens/MobileApply.tsx
// guid: 24785184-5f0a-4b92-8d86-295ffe192d8b
//
// The phone's metadata queue: one book at a time, its current values beside
// the best cached match, and Apply / Skip / No match. It reads the same
// review query as the desktop Review > Metadata lane (whole-book matches only,
// see applyQueueParams). The card and the apply itself (one book per request,
// pinned to the candidate on screen, outcome reported when it lands) are the
// unified review queue's, in components/inbox.

import {
  Box,
  FormControlLabel,
  MenuItem,
  Slider,
  Stack,
  Switch,
  TextField,
  Typography,
} from '@mui/material';
import { getReviewPage } from '../../services/api';
import { MatchResults } from '../../components/inbox/MatchResults';
import { MetadataCard } from '../../components/inbox/MetadataCard';
import { useMatchApply } from '../../components/inbox/useMatchApply';
import { applyQueueParams, isApplicable } from '../applyQueue';
import { NoteBar } from '../../components/inbox/NoteBar';
import { LoadFrame } from '../components';
import { ChipChoice, FilterPanel, SearchBox } from '../FilterPanel';
import { activeCount, APPLY_DEFAULTS, APPLY_PROVIDERS, usePersistedFilters, type ApplyFilters } from '../filters';
import { useLoad } from '../useLoad';

const PAGE = 15;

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
  const [filters, setFilters, resetFilters] = usePersistedFilters('apply', APPLY_DEFAULTS);
  const m = useMatchApply();
  const page = useLoad(
    (signal) => getReviewPage(applyQueueParams(m.skipped, m.applying, PAGE, filters), signal),
    [m.skipped.join(','), m.applying.join(','), JSON.stringify(filters)]
  );
  const filtered = activeCount(filters, APPLY_DEFAULTS) > 0;
  const gone = new Set([...m.skipped, ...m.applying]);
  const rows = (page.data?.results ?? []).filter((r) => isApplicable(r) && !gone.has(r.book.id));
  const row = rows[0];
  const left = page.data ? Math.max(0, page.data.total_count) : undefined;

  return (
    <Stack spacing={1.5}>
      <ApplyFilterPanel f={filters} set={setFilters} reset={resetFilters} />
      <NoteBar note={m.note ? { ok: false, text: m.note } : undefined} onClose={m.clearNote} />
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
          <MetadataCard
            key={row.book.id}
            row={row}
            busy={m.busy}
            onApply={(drop) => void m.apply(row, drop)}
            onSkip={() => m.skip(row.book.id)}
            onNoMatch={() => void m.noMatch(row.book.id)}
          />
        )}
      </LoadFrame>

      <MatchResults results={m.results} onUndo={(id) => void m.undo(id)} />
    </Stack>
  );
}
