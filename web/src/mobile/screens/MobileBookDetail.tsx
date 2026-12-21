// file: web/src/mobile/screens/MobileBookDetail.tsx
// guid: e04d39e6-4290-4117-b292-25f49f4fd85e
//
// One book: its cover and every piece of metadata we hold, its files (track,
// length, size) so a reviewer can tell whether they make one book, a metadata
// search, and Apply on a result.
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
  searchMetadataForBook,
  type Book,
  type MetadataCandidate,
} from '../../services/api';
import { formatBytes, formatDuration } from '../../utils/mediaFormat';
import { CoverThumb, ConfirmDialog, LoadFrame } from '../components';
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

/**
 * The book's cover URL: a local path as is, a remote one through the server's
 * cover proxy, and the book's own cover file when no URL is stored (the same
 * rule as the desktop book page header).
 */
function bookCoverSrc(b: Pick<Book, 'id' | 'cover_url'>): string {
  if (!b.cover_url) return `/api/v1/audiobooks/${encodeURIComponent(b.id)}/cover`;
  return b.cover_url.startsWith('/') ? b.cover_url : `/api/v1/covers/proxy?url=${encodeURIComponent(b.cover_url)}`;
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
            {list.map((f, i) => {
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
        </LoadFrame>
      </CardContent>
    </Card>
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
        {b && <BookCard key={b.id} b={b} />}
      </LoadFrame>

      {b && <FileList bookId={b.id} />}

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
