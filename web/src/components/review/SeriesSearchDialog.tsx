// file: web/src/components/review/SeriesSearchDialog.tsx
// guid: 1f53731e-9102-4c2d-8366-4ab3f26f9826

import { useEffect, useState } from 'react';
import {
  Alert,
  Button,
  Dialog,
  DialogTitle,
  DialogContent,
  DialogActions,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  TextField,
  Typography,
} from '@mui/material';
import * as api from '../../services/api';
import { pinOfCandidate } from '../../lib/candidatePin';
import { formatDuration } from './spine/rowState';

import { position, volumeNumber, runtimeWarning } from './seriesAssignment';

function common(names: (string | undefined)[]) {
  const counts = new Map<string, number>();
  for (const name of names) {
    const key = name?.trim();
    if (key) counts.set(key, (counts.get(key) ?? 0) + 1);
  }
  return [...counts].sort((a, b) => b[1] - a[1])[0]?.[0] ?? '';
}

function describe(c: api.MetadataCandidate) {
  return [
    c.title,
    'Vol. ' + (c.series_position || '?'),
    c.duration_sec ? formatDuration(c.duration_sec) : 'Unknown runtime',
    c.asin || 'No ASIN',
    c.source,
  ].join(' · ');
}

interface Props {
  ids: string[];
  held: boolean;
  onClose: () => void;
  onQueued: (opId: string, ids: string[]) => void;
}

export function SeriesSearchDialog({ ids, held, onClose, onQueued }: Props) {
  const [books, setBooks] = useState<api.Book[]>([]);
  const [series, setSeries] = useState('');
  const [author, setAuthor] = useState('');
  const [results, setResults] = useState<api.MetadataCandidate[]>();
  const [choices, setChoices] = useState<number[]>([]);
  const [busy, setBusy] = useState('');
  const [error, setError] = useState('');

  useEffect(() => {
    const controller = new AbortController();
    api
      .getBooksByIds(ids, controller.signal)
      .then((items) => {
        if (controller.signal.aborted) return;
        const byId = new Map(items.map((b) => [b.id, b]));
        if (ids.some((id) => !byId.has(id)))
          throw new Error(
            'Some selected books are unavailable. Refresh the queue and select them again.'
          );
        const ordered = ids.map((id) => byId.get(id)!);
        setBooks(ordered);
        setSeries(common(ordered.map((b) => b.series_name)));
        setAuthor(common(ordered.map((b) => b.author_name || b.authors?.[0]?.name)));
      })
      .catch((e) => {
        if (!controller.signal.aborted) setError(String(e));
      });
    return () => controller.abort();
  }, [ids]);

  async function search() {
    setBusy('Searching…');
    setError('');
    setResults(undefined);
    try {
      const { results: matches } = await api.searchMetadataForBook(
        ids[0],
        series.trim(),
        author.trim(),
        undefined,
        undefined,
        undefined,
        undefined,
        { browse: true, seriesOnly: true }
      );
      if (matches.some((c) => !c.candidate_hash))
        throw new Error('Series search requires a server that supports series picks.');
      setResults(matches);
      setChoices(
        books.map((b) => {
          const volume = volumeNumber(b);
          return volume === undefined
            ? -1
            : matches.findIndex((c) => position(c.series_position) === volume);
        })
      );
    } catch (e) {
      setError(String(e));
    } finally {
      setBusy('');
    }
  }

  const picks = books.map((_, i) => results?.[choices[i]]);
  const keys = picks.map((c) => c?.asin?.trim().toUpperCase() || c?.candidate_hash);
  const counts = new Map<string, number>();
  for (const key of keys) if (key) counts.set(key, (counts.get(key) ?? 0) + 1);
  const rows = books.map((book, i) => {
    const pick = picks[i];
    const duplicate = (counts.get(keys[i] ?? '') ?? 0) > 1;
    const current = book.asin?.trim();
    const proposed = pick?.asin?.trim();
    const conflict = current && proposed && current.toUpperCase() !== proposed.toUpperCase();
    return {
      book,
      pick,
      duplicate,
      conflict,
      warning: runtimeWarning(book.duration, pick?.duration_sec),
    };
  });
  const pins: Record<string, api.SeriesPin> = {};
  for (const { book, pick, duplicate, conflict } of rows) {
    if (pick?.candidate_hash && !duplicate && !conflict) {
      pins[book.id] = {
        ...pinOfCandidate(pick, pick.candidate_hash),
        origin: 'series',
        book_title: book.title,
        series_pick: pick,
      };
    }
  }
  const ready = Object.keys(pins);
  async function apply() {
    setBusy('Queueing…');
    setError('');
    try {
      const job = await api.batchApplyFromCache(ready, undefined, pins);
      onQueued(job.op_id, ready);
    } catch (e) {
      setError(String(e));
      setBusy('');
    }
  }
  return (
    <Dialog open fullWidth maxWidth="md" onClose={busy ? undefined : onClose}>
      <DialogTitle>Series search</DialogTitle>
      <DialogContent>
        <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1} sx={{ my: 1 }}>
          <TextField
            label="Series"
            fullWidth
            value={series}
            disabled={!!busy || !books.length}
            onChange={(e) => {
              setSeries(e.target.value);
              setResults(undefined);
            }}
          />
          <TextField
            label="Author"
            fullWidth
            value={author}
            disabled={!!busy || !books.length}
            onChange={(e) => {
              setAuthor(e.target.value);
              setResults(undefined);
            }}
          />
          <Button disabled={!!busy || !series.trim() || held} onClick={search}>
            Search
          </Button>
        </Stack>
        {held && (
          <Alert severity="warning">
            Selection changed or pending verification. Close and reopen after it settles.
          </Alert>
        )}
        {error && <Alert severity="error">{error}</Alert>}
        {busy && <Typography role="status">{busy}</Typography>}
        {!books.length && !error && 'Loading selected books…'}
        {results?.length === 0 && (
          <Alert severity="info">
            No results matched this series. Check the series name and author.
          </Alert>
        )}
        {!!results?.length && (
          <>
            <Typography>
              Review each assignment. Apply replaces existing metadata for the confirmed books. Rows
              with errors will be left unchanged.
            </Typography>
            <Table size="small" sx={{ tableLayout: 'fixed' }}>
              <TableHead>
                <TableRow>
                  <TableCell width="35%">Book</TableCell>
                  <TableCell>Proposed result</TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {rows.map(({ book, pick, duplicate, conflict, warning }, i) => (
                  <TableRow key={book.id}>
                    <TableCell sx={{ overflowWrap: 'anywhere' }}>
                      {book.title}
                      <Typography variant="body2">
                        {book.duration ? formatDuration(book.duration) : 'Unknown runtime'}
                      </Typography>
                    </TableCell>
                    <TableCell>
                      <select
                        aria-label={`Result for ${book.title}`}
                        style={{ width: '100%', padding: 8 }}
                        disabled={!!busy}
                        value={choices[i]}
                        onChange={(e) =>
                          setChoices(choices.map((v, j) => (i === j ? Number(e.target.value) : v)))
                        }
                      >
                        <option value={-1}>Leave unchanged</option>
                        {results.map((c, j) => (
                          <option key={j} value={j}>
                            {describe(c)}
                          </option>
                        ))}
                      </select>
                      {pick && <Typography variant="body2">{describe(pick)}</Typography>}
                      {duplicate && (
                        <Alert severity="error">
                          Same result assigned to multiple books. Choose another result or leave one
                          unchanged.
                        </Alert>
                      )}
                      {conflict && (
                        <Alert severity="error">
                          The candidate’s ASIN conflicts with the book’s (book ASIN {book.asin},
                          candidate {pick?.asin}). Use single-book search to confirm an override.
                        </Alert>
                      )}
                      {warning && <Alert severity="warning">{warning}</Alert>}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </>
        )}
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose} disabled={!!busy}>
          Cancel
        </Button>
        <Button variant="contained" disabled={!!busy || held || !ready.length} onClick={apply}>
          Apply ({ready.length})
        </Button>
      </DialogActions>
    </Dialog>
  );
}
