// file: web/src/mobile/screens/MobileBookDetail.tsx
// guid: e04d39e6-4290-4117-b292-25f49f4fd85e
//
// One book: its current metadata, a metadata search, and Apply on a result.
// Apply sends the whole candidate (fields: [] means every field, as the desktop
// "apply all" does) in background mode, so the request returns at once with
// the operation that runs it; the Tasks tab shows its progress. An ASIN
// conflict (409) is shown, not overridden: overriding stays a desktop action
// where the full comparison is on screen.

import { useEffect, useState } from 'react';
import { useParams, useSearchParams } from 'react-router';
import {
  Alert,
  Box,
  Button,
  Card,
  CardActions,
  CardContent,
  CircularProgress,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import {
  applyMetadataCandidate,
  asinConflictOf,
  getBook,
  searchMetadataForBook,
  type MetadataCandidate,
} from '../../services/api';
import { formatDuration } from '../../utils/mediaFormat';
import { ConfirmDialog, LoadFrame } from '../components';
import { errorText, useLoad } from '../useLoad';

function Field({ label, value }: { label: string; value?: string | number | null }) {
  if (value === undefined || value === null || value === '') return null;
  return (
    <Box sx={{ display: 'flex', gap: 1 }}>
      <Typography variant="body2" color="text.secondary" sx={{ minWidth: 84 }}>
        {label}
      </Typography>
      <Typography variant="body2" sx={{ wordBreak: 'break-word' }}>
        {value}
      </Typography>
    </Box>
  );
}

function CandidateCard(props: { c: MetadataCandidate; onApply: () => void; disabled: boolean }) {
  const { c, onApply, disabled } = props;
  return (
    <Card variant="outlined">
      <CardContent sx={{ pb: 1 }}>
        <Typography variant="subtitle1" sx={{ lineHeight: 1.3 }}>
          {c.title}
        </Typography>
        <Typography variant="body2" color="text.secondary">
          {[c.author, c.narrator, c.series && `${c.series}${c.series_position ? ` #${c.series_position}` : ''}`, c.year]
            .filter(Boolean)
            .join(' · ')}
        </Typography>
        <Typography variant="caption" color="text.secondary">
          {c.source} · score {Math.round(c.score)}
          {c.duration_sec ? ` · ${formatDuration(c.duration_sec)}` : ''}
        </Typography>
        {c.apply_check?.asin_conflict && (
          <Typography variant="caption" color="warning.main" sx={{ display: 'block' }}>
            ASIN differs from the book's; apply on desktop to override.
          </Typography>
        )}
      </CardContent>
      <CardActions>
        <Button variant="contained" size="small" disabled={disabled} onClick={onApply}>
          Apply
        </Button>
      </CardActions>
    </Card>
  );
}

export function MobileBookDetail() {
  const { id = '' } = useParams();
  const book = useLoad(() => getBook(id), [id]);
  const [query, setQuery] = useState('');
  const [results, setResults] = useState<MetadataCandidate[]>();
  const [searching, setSearching] = useState(false);
  const [pending, setPending] = useState<MetadataCandidate>();
  const [applying, setApplying] = useState(false);
  const [note, setNote] = useState<{ ok: boolean; text: string }>();

  const search = async () => {
    setSearching(true);
    setNote(undefined);
    try {
      const r = await searchMetadataForBook(id, query.trim() || undefined);
      setResults(r.results);
    } catch (e) {
      setNote({ ok: false, text: errorText(e) });
    } finally {
      setSearching(false);
    }
  };

  // Arriving from Apply's "Other matches" (?search=1): list the matches at once
  // instead of making the reviewer tap Search on a screen they opened to search.
  const [params] = useSearchParams();
  const autoSearch = params.get('search') === '1';
  useEffect(() => {
    if (autoSearch) void search();
    // Once per book; `search` is redefined every render.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [id, autoSearch]);

  const apply = async (c: MetadataCandidate) => {
    setApplying(true);
    try {
      const r = await applyMetadataCandidate(id, c, [], undefined, undefined, { background: true });
      setNote({
        ok: true,
        text: r.operation_id ? 'Applying in the background; see Tasks.' : 'Applied.',
      });
      if (!r.operation_id) book.reload();
    } catch (e) {
      const conflict = asinConflictOf(e);
      setNote({
        ok: false,
        text: conflict
          ? `ASIN conflict: book has ${conflict.bookAsin}, candidate has ${conflict.candidateAsin || 'none'}. Override on desktop.`
          : errorText(e),
      });
    } finally {
      setApplying(false);
    }
  };

  const b = book.data;
  return (
    <Stack spacing={1.5}>
      <LoadFrame loading={book.loading} error={book.error} empty={!b} onRetry={book.reload}>
        {b && (
          <Card variant="outlined">
            <CardContent>
              <Typography variant="h6" component="h2" sx={{ lineHeight: 1.3, mb: 1 }}>
                {b.title}
              </Typography>
              <Field label="Author" value={b.author_name} />
              <Field label="Narrator" value={b.narrator} />
              <Field
                label="Series"
                value={b.series_name ? `${b.series_name}${b.series_position ? ` #${b.series_position}` : ''}` : undefined}
              />
              <Field label="Duration" value={b.duration ? formatDuration(b.duration) : undefined} />
              <Field label="Publisher" value={b.publisher} />
              <Field label="ISBN" value={b.isbn13 || b.isbn10 || b.isbn} />
              <Field label="Format" value={b.format} />
              <Field label="Path" value={b.file_path} />
            </CardContent>
          </Card>
        )}
      </LoadFrame>

      {note && (
        <Alert severity={note.ok ? 'success' : 'error'} onClose={() => setNote(undefined)}>
          {note.text}
        </Alert>
      )}

      <Stack direction="row" spacing={1}>
        <TextField
          size="small"
          fullWidth
          placeholder={b ? `Search (default: ${b.title})` : 'Search'}
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter') void search();
          }}
          slotProps={{ htmlInput: { enterKeyHint: 'search', 'aria-label': 'Metadata search' } }}
        />
        <Button variant="outlined" disabled={searching} onClick={() => void search()}>
          {searching ? <CircularProgress size={20} /> : 'Search'}
        </Button>
      </Stack>

      {results && results.length === 0 && (
        <Typography color="text.secondary" sx={{ textAlign: 'center' }}>
          No matches.
        </Typography>
      )}
      {results?.map((c, i) => (
        <CandidateCard
          key={`${c.source}-${c.asin ?? c.isbn ?? i}`}
          c={c}
          disabled={applying || !!c.apply_check?.asin_conflict}
          onApply={() => setPending(c)}
        />
      ))}

      <ConfirmDialog
        open={pending !== undefined}
        title="Apply this metadata?"
        body={pending ? `Replace this book's metadata with "${pending.title}" from ${pending.source}.` : ''}
        confirmLabel="Apply"
        onClose={() => setPending(undefined)}
        onConfirm={() => {
          const c = pending;
          setPending(undefined);
          if (c) void apply(c);
        }}
      />
    </Stack>
  );
}
