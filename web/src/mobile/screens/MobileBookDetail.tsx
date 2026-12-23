// file: web/src/mobile/screens/MobileBookDetail.tsx
// guid: e04d39e6-4290-4117-b292-25f49f4fd85e
//
// One book: its cover and every piece of metadata we hold, its files (track,
// length, size) so a reviewer can tell whether they make one book, a metadata
// search, and Apply on a result.
// Apply sends the whole candidate (fields: [] means every field, as the desktop
// "apply all" does) in background mode, so the request returns at once with
// the operation that runs it. The page follows that operation, says whether
// the apply landed (or the gate's reason it did not), reloads the book, and
// offers Undo. An ASIN conflict (409) asks first, then applies over the book's
// ASIN the way the desktop dialog does, naming both ASINs.
// The metadata search sits above the file list: a long book has dozens of
// files, and the search is what this page is opened for most.

import { useEffect, useRef, useState } from 'react';
import { useParams, useSearchParams } from 'react-router';
import {
  Alert,
  Box,
  Button,
  Card,
  CardActions,
  CardContent,
  Chip,
  CircularProgress,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import {
  applyMetadataCandidate,
  asinConflictOf,
  getBook,
  getBookFiles,
  getBookOutcomes,
  markNoMatch,
  pollOperationV2,
  searchMetadataForBook,
  undoLastApply,
  type Book,
  type MetadataCandidate,
} from '../../services/api';
import { formatBytes, formatDuration } from '../../utils/mediaFormat';
import { CoverThumb, ConfirmDialog, LoadFrame } from '../components';
import { errorText, useLoad } from '../useLoad';
import { bookCoverSrc } from '../covers';
import { refusalText } from '../applyQueue';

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

const names = (list?: Array<{ name: string }>) => (list && list.length > 0 ? list.map((x) => x.name).join(', ') : undefined);

function BookCard({ b }: { b: Book }) {
  const [coverOk, setCoverOk] = useState(true);
  const [moreDesc, setMoreDesc] = useState(false);
  const src = bookCoverSrc(b);
  const desc = b.description?.trim();
  const longDesc = !!desc && desc.length > 280;
  const year = b.audiobook_release_year || b.print_year;
  const audio = [
    b.codec?.toUpperCase() || b.format?.toUpperCase(),
    b.bitrate ? `${b.bitrate} kbps` : undefined,
    b.sample_rate ? `${(b.sample_rate / 1000).toFixed(1)} kHz` : undefined,
    b.channels === 1 ? 'mono' : b.channels === 2 ? 'stereo' : undefined,
  ]
    .filter(Boolean)
    .join(' · ');
  return (
    <Card variant="outlined">
      <CardContent>
        <Stack direction="row" spacing={1.5} sx={{ mb: 1 }}>
          {coverOk ? (
            <CoverThumb src={src} label={`Cover of ${b.title}`} sx={COVER_SX} onError={() => setCoverOk(false)} />
          ) : (
            <Box sx={{ ...COVER_SX, bgcolor: 'action.hover', display: 'flex', alignItems: 'center', justifyContent: 'center', flexShrink: 0 }}>
              <Typography variant="caption" color="text.secondary">
                no cover
              </Typography>
            </Box>
          )}
          <Box sx={{ minWidth: 0 }}>
            <Typography variant="h6" component="h2" sx={{ lineHeight: 1.3, wordBreak: 'break-word' }}>
              {b.title}
            </Typography>
            <Typography variant="body2" color="text.secondary">
              {[names(b.authors) || b.author_name, year].filter(Boolean).join(' · ')}
            </Typography>
            {(b.marked_for_deletion || b.quarantined_at || b.is_primary_version === false || b.file_exists === false) && (
              <Stack direction="row" spacing={0.5} useFlexGap sx={{ flexWrap: 'wrap', mt: 0.5 }}>
                {b.marked_for_deletion && <Chip size="small" color="error" label="In trash" />}
                {b.quarantined_at && <Chip size="small" color="warning" label="Quarantined" />}
                {b.is_primary_version === false && <Chip size="small" variant="outlined" label="Not the primary version" />}
                {b.file_exists === false && <Chip size="small" color="error" variant="outlined" label="Files missing" />}
              </Stack>
            )}
          </Box>
        </Stack>
        <Field label="Narrator" value={names(b.narrators) || b.narrator} />
        <Field
          label="Series"
          value={b.series_name ? `${b.series_name}${b.series_position ? ` #${b.series_position}` : ''}` : undefined}
        />
        <Field label="Duration" value={b.duration ? formatDuration(b.duration) : undefined} />
        <Field
          label="Audible length"
          value={b.audible_runtime_min ? formatDuration(b.audible_runtime_min * 60) : undefined}
        />
        <Field label="Genre" value={b.genre} />
        <Field label="Language" value={b.language} />
        <Field label="Publisher" value={b.publisher} />
        <Field label="Released" value={b.audiobook_release_year} />
        <Field label="First printed" value={b.print_year && b.print_year !== b.audiobook_release_year ? b.print_year : undefined} />
        <Field label="Edition" value={b.edition && b.edition !== '0' && b.edition.length <= 50 ? b.edition : undefined} />
        <Field label="ASIN" value={b.asin} />
        <Field label="ISBN" value={b.isbn13 || b.isbn10 || b.isbn} />
        <Field label="Audio" value={audio || undefined} />
        <Field label="Size" value={b.file_size ? formatBytes(b.file_size) : undefined} />
        <Field label="Version" value={b.version_notes} />
        <Field label="Progress" value={b.progress_summary} />
        <Field label="Problem" value={b.organize_error || b.quarantine_reason} />
        <Field label="Path" value={b.file_path} />
        {desc && (
          <Box sx={{ mt: 1 }}>
            <Typography
              variant="body2"
              sx={{
                whiteSpace: 'pre-line',
                ...(longDesc && !moreDesc
                  ? { display: '-webkit-box', WebkitLineClamp: 5, WebkitBoxOrient: 'vertical', overflow: 'hidden' }
                  : {}),
              }}
            >
              {desc}
            </Typography>
            {longDesc && (
              <Button size="small" sx={{ px: 0 }} onClick={() => setMoreDesc((m) => !m)}>
                {moreDesc ? 'Less' : 'More'}
              </Button>
            )}
          </Box>
        )}
      </CardContent>
    </Card>
  );
}

const COVER_SX = { width: 96, height: 96, objectFit: 'cover', borderRadius: 1 } as const;

/** The book's files in track order: number, name, length and size, so the reviewer can see they make one book. */
function FileList({ bookId }: { bookId: string }) {
  const files = useLoad((signal) => getBookFiles(bookId, { signal }), [bookId]);
  const list = [...(files.data?.files ?? [])].sort(
    (a, b) =>
      (a.disc_number ?? 0) - (b.disc_number ?? 0) ||
      (a.track_number ?? 0) - (b.track_number ?? 0) ||
      a.file_path.localeCompare(b.file_path)
  );
  const total = list.reduce((s, f) => s + (f.duration ?? 0), 0);
  // A long book has dozens of files: show the first few until asked.
  const [all, setAll] = useState(false);
  const shown = all ? list : list.slice(0, FILES_SHOWN);
  const multiDisc = new Set(list.map((f) => f.disc_number ?? 0)).size > 1;
  return (
    <Card variant="outlined">
      <CardContent>
        <Typography variant="overline" color="text.secondary">
          {files.data
            ? `${list.length} file${list.length === 1 ? '' : 's'}${total > 0 ? ` · ${formatDuration(total)}` : ''}`
            : 'Files'}
        </Typography>
        <LoadFrame loading={files.loading} error={files.error} empty={list.length === 0} emptyText="No files." onRetry={files.reload}>
          <Stack spacing={0.5} component="ol" sx={{ listStyle: 'none', p: 0, m: 0 }}>
            {shown.map((f, i) => {
              const name = f.file_path.split('/').filter(Boolean).pop() ?? f.file_path;
              const num = f.track_number
                ? `${multiDisc && f.disc_number ? `D${f.disc_number} ` : ''}#${f.track_number}`
                : `${i + 1}.`;
              const meta = [
                f.duration ? formatDuration(f.duration) : undefined,
                f.file_size ? formatBytes(f.file_size) : undefined,
                f.codec?.toUpperCase() || f.format?.toUpperCase(),
              ].filter(Boolean);
              return (
                <Box
                  component="li"
                  key={f.id}
                  sx={{ display: 'flex', gap: 1, px: 1, py: 0.75, borderRadius: 1, bgcolor: 'action.hover', minWidth: 0 }}
                >
                  <Typography variant="caption" color="primary" sx={{ minWidth: 34, fontWeight: 600, pt: 0.25 }}>
                    {num}
                  </Typography>
                  <Box sx={{ minWidth: 0, flex: 1 }}>
                    <Typography variant="body2" sx={{ wordBreak: 'break-word', lineHeight: 1.3 }}>
                      {name}
                    </Typography>
                    {f.title && f.title !== name && (
                      <Typography variant="caption" color="text.secondary" sx={{ display: 'block', wordBreak: 'break-word' }}>
                        {f.title}
                      </Typography>
                    )}
                    <Typography variant="caption" color="text.secondary">
                      {meta.join(' · ')}
                    </Typography>
                    {(f.missing || f.file_exists === false) && (
                      <Typography variant="caption" color="error" sx={{ display: 'block' }}>
                        file missing on disk
                      </Typography>
                    )}
                  </Box>
                </Box>
              );
            })}
          </Stack>
          {list.length > shown.length && (
            <Button size="small" onClick={() => setAll(true)}>
              Show all {list.length} files
            </Button>
          )}
        </LoadFrame>
      </CardContent>
    </Card>
  );
}

const FILES_SHOWN = 10;

/** Differences worth a second look before applying, in words. */
function candidateWarnings(c: MetadataCandidate, b?: Book): string[] {
  const out: string[] = [];
  if (b?.duration && c.duration_sec) {
    const diff = Math.abs(b.duration - c.duration_sec);
    if (diff > 600) {
      out.push(`Length differs: the book runs ${formatDuration(b.duration)}, this match ${formatDuration(c.duration_sec)}.`);
    }
  }
  if (b?.language && c.language && b.language.slice(0, 2).toLowerCase() !== c.language.slice(0, 2).toLowerCase()) {
    out.push(`Language differs: the book is ${b.language}, this match is ${c.language}.`);
  }
  if (c.apply_check?.asin_conflict) {
    out.push(`ASIN differs: the book has ${b?.asin ?? 'one'}, this match has ${c.asin ?? 'none'}. Applying asks first.`);
  }
  return out;
}

function CandidateCard(props: { c: MetadataCandidate; book?: Book; onApply: () => void; disabled: boolean }) {
  const { c, book, onApply, disabled } = props;
  const [coverOk, setCoverOk] = useState(!!c.cover_url);
  const warnings = candidateWarnings(c, book);
  return (
    <Card variant="outlined">
      <CardContent sx={{ pb: 1 }}>
        <Stack direction="row" spacing={1.25}>
          {c.cover_url && coverOk && (
            <CoverThumb src={c.cover_url} label={`Cover of ${c.title}`} sx={MATCH_COVER_SX} onError={() => setCoverOk(false)} />
          )}
          <Box sx={{ minWidth: 0 }}>
            <Typography variant="subtitle1" sx={{ lineHeight: 1.3, wordBreak: 'break-word' }}>
              {c.title}
              {c.subtitle ? `: ${c.subtitle}` : ''}
            </Typography>
            <Typography variant="body2" color="text.secondary">
              {[c.author, c.narrator && `read by ${c.narrator}`, c.series && `${c.series}${c.series_position ? ` #${c.series_position}` : ''}`, c.year]
                .filter(Boolean)
                .join(' · ')}
            </Typography>
            <Typography variant="caption" color="text.secondary">
              {[
                c.source,
                // The desktop's scale: a score is a sum of evidence, shown x100.
                `score ${Math.round(c.score * 100)}`,
                c.duration_sec ? formatDuration(c.duration_sec) : undefined,
                c.language,
                c.asin,
              ]
                .filter(Boolean)
                .join(' · ')}
            </Typography>
          </Box>
        </Stack>
        {warnings.map((w) => (
          <Typography key={w} variant="caption" color="warning.main" sx={{ display: 'block', mt: 0.5 }}>
            {w}
          </Typography>
        ))}
      </CardContent>
      <CardActions>
        <Button variant="contained" size="small" disabled={disabled} onClick={onApply}>
          Apply
        </Button>
      </CardActions>
    </Card>
  );
}

const MATCH_COVER_SX = { width: 64, height: 64, objectFit: 'cover', borderRadius: 1 } as const;

/** What happened to the last apply from this page. */
interface ApplyResult {
  state: 'running' | 'applied' | 'refused' | 'error' | 'undone';
  title: string;
  text?: string;
}

export function MobileBookDetail() {
  const { id = '' } = useParams();
  const book = useLoad(() => getBook(id), [id]);
  const [query, setQuery] = useState('');
  const [results, setResults] = useState<MetadataCandidate[]>();
  const [searching, setSearching] = useState(false);
  const [pending, setPending] = useState<MetadataCandidate>();
  const [conflict, setConflict] = useState<{ c: MetadataCandidate; bookAsin: string; candidateAsin: string }>();
  const [applying, setApplying] = useState(false);
  const [result, setResult] = useState<ApplyResult>();
  const [note, setNote] = useState<{ ok: boolean; text: string }>();
  const [confirmNoMatch, setConfirmNoMatch] = useState(false);
  const alive = useRef(new AbortController());
  useEffect(() => {
    const ctrl = new AbortController();
    alive.current = ctrl;
    return () => ctrl.abort();
  }, [id]);

  const search = async (fresh = false) => {
    setSearching(true);
    setNote(undefined);
    try {
      const r = await searchMetadataForBook(
        id,
        query.trim() || undefined,
        undefined,
        undefined,
        undefined,
        undefined,
        fresh || undefined
      );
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

  // Follow a background apply to its outcome: the operation's end, then the
  // book's latest candidate_apply outcome (applied, or the gate's reason).
  const follow = async (opId: string, title: string, since: string) => {
    const signal = alive.current.signal;
    try {
      const op = await pollOperationV2(opId, undefined, 1500, { signal });
      const outcomes = await getBookOutcomes(id, 'candidate_apply');
      if (signal.aborted) return;
      const o = outcomes.latest.candidate_apply;
      if (o && o.at >= since) {
        setResult(o.result === 'ok' ? { state: 'applied', title } : { state: 'refused', title, text: refusalText(o) });
      } else if (op.status !== 'completed') {
        setResult({ state: 'error', title, text: op.error_message || `job ${op.status}` });
      } else {
        setResult({ state: 'applied', title });
      }
      book.reload();
    } catch (e) {
      if (!signal.aborted) setResult({ state: 'error', title, text: errorText(e) });
    }
  };

  const apply = async (c: MetadataCandidate, overrideAsin?: string) => {
    setApplying(true);
    setNote(undefined);
    const since = new Date(Date.now() - 5000).toISOString();
    try {
      const r = await applyMetadataCandidate(id, c, [], undefined, overrideAsin, { background: true });
      setResults(undefined);
      if (r.operation_id) {
        setResult({ state: 'running', title: c.title });
        void follow(r.operation_id, c.title, since);
      } else {
        setResult({ state: 'applied', title: c.title });
        book.reload();
      }
    } catch (e) {
      const ac = asinConflictOf(e);
      if (ac && !overrideAsin) setConflict({ c, bookAsin: ac.bookAsin, candidateAsin: ac.candidateAsin });
      else setNote({ ok: false, text: errorText(e) });
    } finally {
      setApplying(false);
    }
  };

  const undo = async () => {
    try {
      await undoLastApply(id);
      setResult((r) => (r ? { ...r, state: 'undone', text: undefined } : r));
      book.reload();
    } catch (e) {
      setNote({ ok: false, text: `Undo failed: ${errorText(e)}` });
    }
  };

  const noMatch = async () => {
    try {
      await markNoMatch(id);
      setNote({ ok: true, text: 'Marked no match. It will stay out of the Apply queue.' });
      setResults(undefined);
      book.reload();
    } catch (e) {
      setNote({ ok: false, text: errorText(e) });
    }
  };

  const b = book.data;
  return (
    <Stack spacing={1.5}>
      <LoadFrame loading={book.loading && !b} error={book.error} empty={!b} onRetry={book.reload}>
        {b && <BookCard key={b.id} b={b} />}
      </LoadFrame>

      {result && (
        <Alert
          severity={result.state === 'applied' ? 'success' : result.state === 'running' || result.state === 'undone' ? 'info' : 'warning'}
          action={
            result.state === 'applied' ? (
              <Button color="inherit" size="small" onClick={() => void undo()}>
                Undo
              </Button>
            ) : undefined
          }
          onClose={result.state === 'running' ? undefined : () => setResult(undefined)}
        >
          <strong>{result.title}</strong>
          {' — '}
          {result.state === 'running'
            ? 'applying…'
            : result.state === 'applied'
              ? 'applied'
              : result.state === 'undone'
                ? 'undone'
                : `not applied: ${result.text ?? ''}`}
        </Alert>
      )}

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
      <Stack direction="row" spacing={1} sx={{ mt: -0.5 }}>
        <Button size="small" disabled={searching} onClick={() => void search(true)}>
          Search again, skip the cache
        </Button>
        <Button size="small" color="inherit" sx={{ ml: 'auto' }} onClick={() => setConfirmNoMatch(true)}>
          No match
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
          book={b}
          disabled={applying}
          onApply={() => setPending(c)}
        />
      ))}

      {b && <FileList bookId={b.id} />}

      <ConfirmDialog
        open={pending !== undefined}
        title="Apply this metadata?"
        body={pending ? `Replace this book's metadata with "${pending.title}" from ${pending.source}. Undo is offered after.` : ''}
        confirmLabel="Apply"
        onClose={() => setPending(undefined)}
        onConfirm={() => {
          const c = pending;
          setPending(undefined);
          if (c) void apply(c);
        }}
      />
      <ConfirmDialog
        open={conflict !== undefined}
        title="Replace the book's ASIN?"
        body={
          conflict
            ? `The book has ASIN ${conflict.bookAsin}; "${conflict.c.title}" has ${conflict.candidateAsin || 'none'}. ` +
              'An ASIN names one exact product, so only go on if you are sure the book is this one.'
            : ''
        }
        confirmLabel="Apply anyway"
        onClose={() => setConflict(undefined)}
        onConfirm={() => {
          const x = conflict;
          setConflict(undefined);
          if (x) void apply(x.c, x.bookAsin);
        }}
      />
      <ConfirmDialog
        open={confirmNoMatch}
        title="Mark as no match?"
        body="Record that no provider has this book. It leaves the Apply queue and shows under Marked no match in Find books."
        confirmLabel="No match"
        onClose={() => setConfirmNoMatch(false)}
        onConfirm={() => {
          setConfirmNoMatch(false);
          void noMatch();
        }}
      />
    </Stack>
  );
}
