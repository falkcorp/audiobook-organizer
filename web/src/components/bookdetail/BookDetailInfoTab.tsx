// file: web/src/components/bookdetail/BookDetailInfoTab.tsx
// guid: e5f6a7b8-c9d0-1234-efab-345678901234

import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { Link as RouterLink } from 'react-router';
import {
  Alert,
  Box,
  Chip,
  Grid,
  LinearProgress,
  Link as MuiLink,
  Paper,
  Rating,
  Stack,
  TextField,
  Tooltip,
  Typography,
} from '@mui/material';
import LabelIcon from '@mui/icons-material/Label';
import type { Book, SegmentTags } from '../../services/api';
import * as api from '../../services/api';
import { formatDuration, formatBytes } from './bookDetailUtils';
import { WhisperIntroPanel } from './WhisperIntroPanel';
import { CoverTextPanel } from './CoverTextPanel';
import { pagePaths, authorPath } from '../../lib/pagePaths';

export interface BookDetailInfoTabProps {
  book: Book;
  bookId: string;
  singleSelectedId: string | null;
  segmentTags: SegmentTags | null;
  segmentTagsLoading: boolean;
  detailedTags: api.DetailedBookTag[];
  toast: (msg: string, severity: 'success' | 'error' | 'warning' | 'info') => void;
}

// InfoField is the shape of one label/value cell in the Info grid. It is named
// rather than inferred because one field (Author) carries a rendered `node`
// instead of a plain string, and inference across the two array literals
// widened that node to `{}`.
interface InfoField {
  label: string;
  value?: string | null;
  node?: ReactNode;
}

export const BookDetailInfoTab = ({
  book,
  bookId,
  singleSelectedId,
  segmentTags,
  segmentTagsLoading,
  detailedTags,
  toast,
}: BookDetailInfoTabProps) => {
  // The Author field is a link to the author's page when — and only when — we
  // actually hold an author id. `book.authors[]` carries one per credited
  // author; the legacy `author_name` string does not, so that fallback stays
  // plain text rather than becoming a link that goes nowhere. Rendering a
  // control that looks clickable but is not is worse than rendering text.
  //
  // Real anchors (RouterLink), not onClick buttons: an href is what makes
  // middle-click, open-in-new-tab and copy-link work (TASK-166).
  const authorNode: ReactNode = useMemo(() => {
    const entries = book.authors ?? [];
    const linkable = entries.filter((a) => typeof a.id === 'number' && a.id > 0);
    if (linkable.length === 0) return null;
    return (
      <>
        {linkable.map((a, i) => (
          <span key={a.id}>
            {i > 0 && ' & '}
            <MuiLink component={RouterLink} to={authorPath(a.id)} underline="hover">
              {a.name}
            </MuiLink>
          </span>
        ))}
      </>
    );
  }, [book.authors]);

  // The Series field links to the library filtered by `series_id`, the
  // server's dedicated exact-match param (TASK-167). Not the `series` field
  // filter: that is a case-insensitive substring match on the series NAME
  // (service_filtering.go fieldMatchesValue), so a link for "Dune" would also
  // list "Dune Chronicles". No id, no link — the name stays plain text.
  //
  // Deliberately NOT ordered by position in the series: the list endpoint has
  // no sort key for it (database.bookSortComparators has "series", which
  // orders by series name and is all ties inside one series), so the view
  // keeps the library's current sort rather than implying an order the
  // server cannot produce.
  const seriesNode: ReactNode = useMemo(() => {
    const id = book.series_id;
    if (typeof id !== 'number' || id <= 0) return null;
    // An id with no name is a data inconsistency, not "no series": still link,
    // labelled by the id, rather than hiding a working filter.
    const name = book.series_name || `Series ${id}`;
    const label = book.series_position ? `${name} #${book.series_position}` : name;
    return (
      <MuiLink component={RouterLink} to={`${pagePaths.library}?series_id=${id}`} underline="hover">
        {label}
      </MuiLink>
    );
  }, [book.series_id, book.series_name, book.series_position]);

  // The caller's own rating. It comes from its own route, never from the book,
  // and can be edited only once it has loaded.
  const [ratingFor, setRatingFor] = useState<string | null>(null);
  const [ratingFailed, setRatingFailed] = useState(false);
  const [ratingOverall, setRatingOverall] = useState<number | null>(null);
  const [ratingStory, setRatingStory] = useState<number | null>(null);
  const [ratingPerformance, setRatingPerformance] = useState<number | null>(null);
  const [ratingNotes, setRatingNotes] = useState<string>('');
  const savedNotesRef = useRef('');
  const ratingReady = ratingFor === bookId;

  useEffect(() => {
    if (!bookId) return;
    let stale = false;
    setRatingFor(null);
    setRatingFailed(false);
    api
      .getBookRating(bookId)
      .catch(() => {
        if (!stale) setRatingFailed(true);
        return undefined;
      })
      .then((rating) => {
        if (stale || rating === undefined) return;
        setRatingOverall(rating?.overall ?? null);
        setRatingStory(rating?.story ?? null);
        setRatingPerformance(rating?.performance ?? null);
        setRatingNotes(rating?.notes ?? '');
        savedNotesRef.current = rating?.notes ?? '';
        setRatingFor(bookId);
      });
    return () => {
      stale = true;
    };
  }, [bookId]);

  // Parts changed within half a second are saved together. Leaving the book
  // saves what is still waiting.
  const pendingRatingRef = useRef<api.RatingPatchBody>({});
  const ratingDebounceRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const flushRating = useCallback(async () => {
    if (ratingDebounceRef.current) clearTimeout(ratingDebounceRef.current);
    ratingDebounceRef.current = null;
    const patch = pendingRatingRef.current;
    pendingRatingRef.current = {};
    if (Object.keys(patch).length === 0) return;
    try {
      await api.patchAudiobookRating(bookId, patch);
      toast('Rating saved', 'success');
    } catch {
      toast('Failed to save rating', 'error');
    }
  }, [bookId, toast]);
  const flushRatingRef = useRef(flushRating);
  useEffect(() => {
    flushRatingRef.current = flushRating;
  }, [flushRating]);
  useEffect(() => {
    const flush = flushRatingRef.current;
    return () => void flush();
  }, [bookId]);

  const saveRating = (patch: api.RatingPatchBody) => {
    pendingRatingRef.current = { ...pendingRatingRef.current, ...patch };
    if (ratingDebounceRef.current) clearTimeout(ratingDebounceRef.current);
    ratingDebounceRef.current = setTimeout(() => void flushRating(), 500);
  };

  const handleRatingOverallChange = (_: unknown, value: number | null) => {
    setRatingOverall(value);
    saveRating({ overall: value });
  };

  const handleRatingStoryChange = (_: unknown, value: number | null) => {
    setRatingStory(value);
    saveRating({ story: value });
  };

  const handleRatingPerformanceChange = (_: unknown, value: number | null) => {
    setRatingPerformance(value);
    saveRating({ performance: value });
  };

  const handleRatingNotesBlur = () => {
    if (ratingNotes === savedNotesRef.current) return;
    savedNotesRef.current = ratingNotes;
    saveRating({ notes: ratingNotes || null });
  };

  return (
    <>
      <Paper sx={{ p: 3, mb: 3 }}>
        {singleSelectedId && segmentTags ? (
          <>
            {segmentTagsLoading && <LinearProgress sx={{ mb: 2 }} />}
            <Typography
              variant="subtitle2"
              gutterBottom
              sx={{
                color: 'text.secondary',
              }}
            >
              File-specific info for: {segmentTags.file_path.split('/').pop()}
            </Typography>
            <Grid container spacing={2}>
              {[
                { label: 'Filename', value: segmentTags.file_path.split('/').pop() },
                { label: 'Format', value: segmentTags.format?.toUpperCase() },
                { label: 'Duration', value: formatDuration(segmentTags.duration_sec) },
                {
                  label: 'Size',
                  value: formatBytes(segmentTags.size_bytes),
                },
                {
                  label: 'Track Number',
                  value:
                    segmentTags.track_number != null
                      ? `${segmentTags.track_number}${segmentTags.total_tracks ? ` of ${segmentTags.total_tracks}` : ''}`
                      : undefined,
                },
                { label: 'Codec', value: segmentTags.tags?.codec },
                {
                  label: 'Bitrate',
                  value: segmentTags.tags?.bitrate ? `${segmentTags.tags.bitrate} kbps` : undefined,
                },
                {
                  label: 'Sample Rate',
                  value: segmentTags.tags?.sample_rate
                    ? `${segmentTags.tags.sample_rate} Hz`
                    : undefined,
                },
              ]
                .filter(
                  (item) =>
                    item.value !== undefined &&
                    item.value !== '' &&
                    item.value !== null &&
                    item.value !== '\u2014'
                )
                .map((item) => (
                  <Grid
                    key={item.label}
                    size={{
                      xs: 12,
                      sm: 6,
                      md: 4,
                    }}
                  >
                    <Box
                      sx={{
                        p: 2,
                        borderRadius: 1,
                        bgcolor: 'background.default',
                        border: '1px solid',
                        borderColor: 'divider',
                        height: '100%',
                      }}
                    >
                      <Typography
                        variant="caption"
                        sx={{
                          color: 'text.secondary',
                          textTransform: 'uppercase',
                        }}
                      >
                        {item.label}
                      </Typography>
                      <Typography variant="body1">{item.value as string}</Typography>
                    </Box>
                  </Grid>
                ))}
            </Grid>
            {segmentTags.tags_read_error && (
              <Alert severity="warning" sx={{ mt: 2 }}>
                Tag read error: {segmentTags.tags_read_error}
              </Alert>
            )}
            {segmentTags.used_filename_fallback && (
              <Alert severity="info" sx={{ mt: 2 }}>
                Some metadata was extracted from the filename because embedded tags were incomplete.
              </Alert>
            )}
          </>
        ) : (
          <>
            {singleSelectedId && segmentTagsLoading && <LinearProgress sx={{ mb: 2 }} />}
            <Grid container spacing={2}>
              {(() => {
                const authorVal =
                  book.authors && book.authors.length > 0
                    ? book.authors.map((a) => a.name).join(' & ')
                    : book.author_name || '';
                const narratorVal =
                  book.narrators && book.narrators.length > 0
                    ? book.narrators.map((n) => n.name).join(' & ')
                    : book.narrator || '';
                const coreFields: InfoField[] = [
                  { label: 'Title', value: book.title || '' },
                  { label: 'Author', value: authorVal, node: authorNode },
                  { label: 'Narrator', value: narratorVal },
                  { label: 'Language', value: book.language || '' },
                  {
                    label: 'Series',
                    value: book.series_name
                      ? `${book.series_name}${book.series_position ? ` #${book.series_position}` : ''}`
                      : '',
                    node: seriesNode,
                  },
                ];
                const dynamicFields: InfoField[] = [
                  { label: 'Publisher', value: book.publisher },
                  {
                    label: 'Release Year',
                    value: book.audiobook_release_year
                      ? String(book.audiobook_release_year)
                      : undefined,
                  },
                  {
                    label: 'Print Year',
                    value: book.print_year ? String(book.print_year) : undefined,
                  },
                  { label: 'ISBN 13', value: book.isbn13 },
                  { label: 'ISBN 10', value: book.isbn10 },
                  { label: 'Genre', value: book.genre },
                  { label: 'Format', value: book.format?.toUpperCase() },
                  { label: 'Codec', value: book.codec },
                  { label: 'Bitrate', value: book.bitrate ? `${book.bitrate} kbps` : undefined },
                  {
                    label: 'Duration',
                    value: book.duration ? formatDuration(book.duration) : undefined,
                  },
                  {
                    label: 'Audible Runtime',
                    value: (() => {
                      if (!book.audible_runtime_min) return undefined;
                      const h = Math.floor(book.audible_runtime_min / 60);
                      const m = book.audible_runtime_min % 60;
                      return h > 0 ? `${h}h ${m}m` : `${m}m`;
                    })(),
                  },
                  {
                    label: 'Edition',
                    value:
                      book.edition && book.edition !== '0' && book.edition.length <= 50
                        ? book.edition
                        : undefined,
                  },
                  {
                    label: 'Description',
                    value:
                      book.description ||
                      (book.edition && book.edition.length > 50 ? book.edition : undefined),
                  },
                  { label: 'Work ID', value: book.work_id },
                ].filter(
                  (item) => item.value !== undefined && item.value !== '' && item.value !== null
                );
                return [...coreFields, ...dynamicFields].map((item) => (
                  <Grid
                    key={item.label}
                    size={{
                      xs: 12,
                      sm: item.label === 'Description' ? 12 : 6,
                      md: item.label === 'Description' ? 12 : 4,
                    }}
                  >
                    <Box
                      sx={{
                        p: 2,
                        borderRadius: 1,
                        bgcolor: 'background.default',
                        border: '1px solid',
                        borderColor: 'divider',
                        height: '100%',
                      }}
                    >
                      <Typography
                        variant="caption"
                        sx={{
                          color: 'text.secondary',
                          textTransform: 'uppercase',
                          letterSpacing: 0.5,
                        }}
                      >
                        {item.label}
                      </Typography>
                      {'node' in item && item.node ? (
                        // A Box, not a Typography with component="div": the field
                        // value here is a node of interactive elements (links), and
                        // a Box keeps it out of the <p> a body1 Typography renders.
                        <Box sx={{ typography: 'body1', color: 'text.primary' }}>{item.node}</Box>
                      ) : (
                        <Typography
                          variant="body1"
                          sx={{ color: item.value ? 'text.primary' : 'text.disabled' }}
                        >
                          {item.value || '\u2014'}
                        </Typography>
                      )}
                    </Box>
                  </Grid>
                ));
              })()}
              {/* Duration delta warning chip — shown when actual audio differs from Audible runtime by >5 min */}
              {book.duration_delta_sec != null &&
                Math.abs(book.duration_delta_sec) > 300 &&
                (() => {
                  const absDelta = Math.abs(book.duration_delta_sec!);
                  const sign = book.duration_delta_sec! > 0 ? '+' : '-';
                  const totalMin = Math.floor(absDelta / 60);
                  const h = Math.floor(totalMin / 60);
                  const m = totalMin % 60;
                  const deltaLabel =
                    absDelta >= 60
                      ? h > 0
                        ? `${sign}${h}h ${m}m off from Audible`
                        : `${sign}${m}m off from Audible`
                      : `${sign}${absDelta}s off from Audible`;
                  return (
                    <Grid size={12}>
                      <Tooltip title="Difference between actual audio duration and Audible's listed runtime">
                        <Chip color="warning" label={deltaLabel} size="small" />
                      </Tooltip>
                    </Grid>
                  );
                })()}
            </Grid>
          </>
        )}
      </Paper>

      {/* Star rating widget — RATE-2 */}
      <Paper sx={{ p: 3, mb: 3 }}>
        <Typography
          variant="subtitle1"
          gutterBottom
          sx={{
            fontWeight: 600,
          }}
        >
          Your Rating
        </Typography>
        {ratingFailed && (
          <Alert severity="error" sx={{ mb: 2 }}>
            Your rating could not be loaded. Reload the page to try again.
          </Alert>
        )}
        <Stack spacing={2}>
          {(
            [
              { label: 'Overall', value: ratingOverall, onChange: handleRatingOverallChange },
              { label: 'Story', value: ratingStory, onChange: handleRatingStoryChange },
              {
                label: 'Performance',
                value: ratingPerformance,
                onChange: handleRatingPerformanceChange,
              },
            ] as const
          ).map(({ label, value, onChange }) => (
            <Box key={label} sx={{ display: 'flex', alignItems: 'center', gap: 2 }}>
              <Typography variant="body2" sx={{ width: 110, flexShrink: 0 }}>
                {label}
              </Typography>
              <Rating
                name={`rating-${label.toLowerCase()}`}
                value={ratingReady ? value : null}
                onChange={onChange}
                precision={0.5}
                max={5}
                disabled={!ratingReady}
              />
              {ratingReady && value != null && (
                <Typography
                  variant="caption"
                  sx={{
                    color: 'text.secondary',
                  }}
                >
                  {value.toFixed(1)} / 5
                </Typography>
              )}
            </Box>
          ))}
          <Box>
            <Typography variant="body2" sx={{ mb: 0.5 }}>
              Notes
            </Typography>
            <TextField
              multiline
              minRows={2}
              maxRows={6}
              fullWidth
              placeholder="Your thoughts on this audiobook…"
              value={ratingReady ? ratingNotes : ''}
              disabled={!ratingReady}
              slotProps={{ htmlInput: { maxLength: 2000 } }}
              onChange={(e) => setRatingNotes(e.target.value)}
              onBlur={handleRatingNotesBlur}
              size="small"
            />
          </Box>
        </Stack>
      </Paper>

      {/* Tags section — Audible Categories + Your Labels (CAT-1 / PR #548) */}
      {detailedTags.length > 0 && (
        <Paper sx={{ p: 3, mb: 3 }}>
          <Typography
            variant="subtitle1"
            gutterBottom
            sx={{
              fontWeight: 600,
            }}
          >
            Tags
          </Typography>
          {detailedTags.filter((t) => t.source !== 'user').length > 0 && (
            <>
              <Typography
                variant="subtitle2"
                gutterBottom
                sx={{
                  color: 'text.secondary',
                }}
              >
                Audible Categories
              </Typography>
              <Box
                sx={{
                  display: 'flex',
                  flexWrap: 'wrap',
                  gap: 1,
                  mb: detailedTags.some((t) => t.source === 'user') ? 2 : 0,
                }}
              >
                {detailedTags
                  .filter((t) => t.source !== 'user')
                  .map((t) => (
                    <Chip
                      key={t.tag}
                      label={t.tag}
                      size="small"
                      variant="outlined"
                      icon={<LabelIcon />}
                    />
                  ))}
              </Box>
            </>
          )}
          {detailedTags.filter((t) => t.source === 'user').length > 0 && (
            <>
              <Typography
                variant="subtitle2"
                gutterBottom
                sx={{
                  color: 'text.secondary',
                }}
              >
                Your Labels
              </Typography>
              <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: 1 }}>
                {detailedTags
                  .filter((t) => t.source === 'user')
                  .map((t) => (
                    <Chip key={t.tag} label={t.tag} size="small" />
                  ))}
              </Box>
            </>
          )}
        </Paper>
      )}

      <WhisperIntroPanel book={book} />
      <CoverTextPanel bookId={bookId} />
    </>
  );
};
