// file: web/src/components/audiobooks/MetadataSearchDialog.tsx
// guid: 8a9b0c1d-2e3f-4a5b-6c7d-8e9f0a1b2c3d

import { useCallback, useEffect, useState, useRef } from 'react';
import { applyFieldClick } from './fieldRangeSelect';
import {
  Alert,
  Avatar,
  Box,
  Button,
  Checkbox,
  Chip,
  CircularProgress,
  Collapse,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControlLabel,
  IconButton,
  InputAdornment,
  Stack,
  Switch,
  TextField,
  Tooltip,
  Typography,
} from '@mui/material';
import SearchIcon from '@mui/icons-material/Search';
import RefreshIcon from '@mui/icons-material/Refresh';
import ExpandMoreIcon from '@mui/icons-material/ExpandMore';
import ExpandLessIcon from '@mui/icons-material/ExpandLess';
import HeadphonesIcon from '@mui/icons-material/Headphones';
import WarningAmberIcon from '@mui/icons-material/WarningAmber';
import type { Book, MetadataCandidate } from '../../services/api';
import * as api from '../../services/api';
import { rankScoreOf } from './rankScore';
import { SearchOutcomeNote, type SearchOutcome } from './SearchOutcomeNote';
import { OwnerRejectedChip } from './OwnerRejectedChip';
import { clearUnrejected } from './ownerRejected';
import {
  METADATA_APPLY_FIELD_LABELS,
  candidateApplyFieldValue,
} from '../../config/metadataApplyFields';
import {
  candidateFields,
  stagedFieldCount,
  submitStagedApply,
  type StagedPick,
} from './stagedMetadataApply';

interface MetadataSearchDialogProps {
  open: boolean;
  book: Book;
  onClose: () => void;
  onApplied: (updatedBook: Book) => void;
  toast: (
    message: string,
    severity?: 'success' | 'error' | 'warning' | 'info',
    action?: { label: string; onClick: () => void }
  ) => void;
}

function humanizeField(field: string): string {
  return METADATA_APPLY_FIELD_LABELS[field as keyof typeof METADATA_APPLY_FIELD_LABELS] || field.replace(/_/g, ' ').replace(/\b\w/g, (c) => c.toUpperCase());
}

const SOURCE_COLORS: Record<string, 'primary' | 'secondary' | 'success' | 'warning' | 'info'> = {
  openlibrary: 'primary',
  google_books: 'secondary',
  audible: 'success',
  goodreads: 'warning',
  manual: 'info',
};

export function MetadataSearchDialog({
  open,
  book,
  onClose,
  onApplied,
  toast,
}: MetadataSearchDialogProps) {
  const [query, setQuery] = useState('');
  const [authorQuery, setAuthorQuery] = useState('');
  const [narratorQuery, setNarratorQuery] = useState('');
  const [seriesQuery, setSeriesQuery] = useState('');
  const [showAdvanced, setShowAdvanced] = useState(false);
  const [results, setResults] = useState<MetadataCandidate[]>([]);
  const [loading, setLoading] = useState(false);
  const [outcome, setOutcome] = useState<SearchOutcome | null>(null);
  // Held as the candidate object, not a list index: the filter, the sort and
  // a re-search all reorder the list, and an index would then point at
  // another candidate.
  const [expandedCard, setExpandedCard] = useState<MetadataCandidate | null>(null);
  // Field ticks belong to ONE candidate. They were one Set shared by every
  // card, so ticks made on card A were sent with card B's Apply Selected.
  const [fieldSelection, setFieldSelection] = useState<{
    candidate: MetadataCandidate | null;
    fields: Set<string>;
  }>({ candidate: null, fields: new Set() });
  // Anchor for shift-click range selection over the visible field rows.
  const fieldAnchorRef = useRef<string | null>(null);
  // The change the dialog applies when it closes. Picking never disables
  // anything: a new pick replaces this one, Discard clears it.
  const [staged, setStaged] = useState<StagedPick | null>(null);
  const [sourcesTried, setSourcesTried] = useState<string[]>([]);
  const [sourcesFailed, setSourcesFailed] = useState<Record<string, string>>({});
  const [cacheBadge, setCacheBadge] = useState<{
    fromCache: boolean;
    isFresh: boolean;
    fetchedAt?: string;
  } | null>(null);
  const [previewCover, setPreviewCover] = useState<string | null>(null);
  const [sourceFilter, setSourceFilter] = useState<string | null>(null);
  const [sortResults, setSortResults] = useState<'score' | 'source'>('score');
  const [writeToFiles, setWriteToFiles] = useState(true);
  const [useRerank, setUseRerank] = useState(false);
  // A pick waiting for the user to confirm it over an ASIN conflict: the
  // candidate names another ASIN than the book carries (the search's
  // apply_check). Confirming stages it with the override; a conflict the
  // search did not flag is caught by the server at submit and offered again
  // from the toast (submitStagedApply).
  const [asinOverride, setAsinOverride] = useState<{
    candidate: MetadataCandidate;
    fields?: string[];
    bookAsin: string;
    candidateAsin: string;
    detail: string;
  } | null>(null);

  // Auto-populate query and search on open
  useEffect(() => {
    if (open && book) {
      const q = book.title || '';
      const a = book.author_name || '';
      const n = book.narrator || '';
      const s = book.series_name || '';
      setQuery(q);
      setAuthorQuery(a);
      setNarratorQuery(n);
      setSeriesQuery(s);
      setShowAdvanced(false);
      setResults([]);
      setExpandedCard(null);
      setFieldSelection({ candidate: null, fields: new Set() });
      setStaged(null);
      setAsinOverride(null);
      // Search with author + narrator (series can over-constrain results)
      doSearch(q, a, n);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, book?.id]);

  const doSearch = useCallback(
    async (
      searchQuery: string,
      author?: string,
      narrator?: string,
      series?: string,
      refresh?: boolean,
      anyAuthor = false
    ) => {
      if (!book?.id) return;
      setLoading(true);
      setOutcome(null);
      try {
        const resp = await api.searchMetadataForBook(
          book.id,
          searchQuery,
          author || undefined,
          narrator || undefined,
          series || undefined,
          useRerank || undefined,
          refresh,
          anyAuthor ? { browse: true } : undefined
        );
        setResults(resp.results || []);
        setOutcome({
          query: searchQuery.trim(),
          author: author || book.author_name || '',
          searchedSeries: resp.searched_series,
          anyAuthor,
        });
        setSourcesTried(resp.sources_tried || []);
        setSourcesFailed(resp.sources_failed || {});
        // METADATA-CACHED-MATCHER: surface cache provenance so the user
        // knows whether they're looking at a cached or freshly-fetched
        // set. from_cache=undefined for legacy alt-query searches that
        // never touch the cache.
        if (resp.from_cache !== undefined) {
          setCacheBadge({
            fromCache: !!resp.from_cache,
            isFresh: resp.is_fresh !== false,
            fetchedAt: resp.fetched_at,
          });
        } else {
          setCacheBadge(null);
        }
      } catch (err) {
        toast(err instanceof Error ? err.message : 'Search failed', 'error');
        setResults([]);
      } finally {
        setLoading(false);
      }
    },
    [book?.id, book?.author_name, toast, useRerank]
  );

  const handleSearch = () => {
    doSearch(query, authorQuery, narratorQuery, seriesQuery);
  };
  // The per-book search keeps only this author's results. The browse search
  // answers with everyone's.
  const handleAnyAuthor = () => {
    const title = outcome?.query || outcome?.searchedSeries || '';
    doSearch(title, undefined, undefined, undefined, undefined, true);
  };
  // METADATA-CACHED-MATCHER: bypass the persistent cache so a user
  // explicitly asking for fresh metadata re-runs every source.
  const handleRefresh = () => {
    doSearch(query, authorQuery, narratorQuery, seriesQuery, true);
  };

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === 'Enter') {
      handleSearch();
    }
  };

  // stage records a pick, asking first when the search flagged the
  // candidate's ASIN as conflicting with the book's.
  const stage = (candidate: MetadataCandidate, fields: string[] | undefined) => {
    const check = candidate.apply_check;
    // The server refuses an owner-rejected candidate (409 owner_rejected),
    // so it is never staged: say why instead.
    if (check?.owner_rejected) {
      toast('You rejected this candidate for this book. Undo the rejection to apply it.', 'warning');
      return;
    }
    if (check?.asin_conflict && check.book_asin) {
      setAsinOverride({
        candidate,
        fields,
        bookAsin: check.book_asin,
        candidateAsin: candidate.asin ?? '',
        detail: check.detail ?? '',
      });
      return;
    }
    setStaged({ candidate, fields });
  };

  const confirmAsinOverride = () => {
    if (!asinOverride) return;
    const { candidate, fields, bookAsin } = asinOverride;
    setAsinOverride(null);
    setStaged({ candidate, fields, overrideAsin: bookAsin });
  };

  const handlePickAll = (candidate: MetadataCandidate) => {
    stage(candidate, undefined);
  };

  const handleStageSelected = (candidate: MetadataCandidate) => {
    const fields =
      fieldSelection.candidate === candidate ? Array.from(fieldSelection.fields) : [];
    if (fields.length === 0) {
      toast('Select at least one field to stage', 'warning');
      return;
    }
    stage(candidate, fields);
  };

  // Closing applies what is staged (Escape, backdrop and the footer button
  // alike): the owner asked for one apply when the window closes, not one per
  // click. The apply is handed off and NOT awaited, so the dialog is gone at
  // once and the reviewer moves on while it runs in the background.
  const handleClose = () => {
    if (staged) {
      void submitStagedApply({ book, pick: staged, writeToFiles, toast, onApplied });
      setStaged(null);
    }
    onClose();
  };

  // Discard drops the staged pick and closes WITHOUT applying anything.
  const handleDiscardAndClose = () => {
    setStaged(null);
    onClose();
  };

  const handleMarkNoMatch = async () => {
    try {
      await api.markNoMatch(book.id);
      toast('Marked as no match found', 'info');
      onClose();
    } catch (err) {
      toast(err instanceof Error ? err.message : 'Failed to mark as no match', 'error');
    }
  };

  // Plain click toggles; shift-click selects the whole visible range from the
  // last-clicked field (file-manager semantics). See fieldRangeSelect.ts. A
  // click on another candidate's fields starts a fresh selection for it.
  const handleFieldClick = (
    candidate: MetadataCandidate,
    field: string,
    shiftKey: boolean,
    visibleFields: string[]
  ) => {
    setFieldSelection((prev) => {
      const same = prev.candidate === candidate;
      const r = applyFieldClick(
        same ? prev.fields : new Set<string>(),
        field,
        shiftKey,
        same ? fieldAnchorRef.current : null,
        visibleFields
      );
      fieldAnchorRef.current = r.anchor;
      return { candidate, fields: r.next };
    });
  };

  const stagedCount = staged ? stagedFieldCount(staged) : 0;

  return (
    <Dialog open={open} onClose={handleClose} maxWidth="md" fullWidth>
      <DialogTitle>Search Metadata</DialogTitle>
      <DialogContent>
        {staged ? (
          <Alert
            severity="info"
            data-testid="staged-pick"
            sx={{ mb: 2 }}
            action={
              <Button color="inherit" size="small" onClick={() => setStaged(null)}>
                Discard
              </Button>
            }
          >
            Staged: {stagedCount} field{stagedCount === 1 ? '' : 's'} from{' '}
            {staged.candidate.source} &mdash; &ldquo;{staged.candidate.title}&rdquo;
            {staged.overrideAsin ? ' (over the ASIN conflict)' : ''}. Applied in the background
            when you close this window; picking another result replaces it.
          </Alert>
        ) : (
          <Typography variant="body2" sx={{ mb: 2, color: 'text.secondary' }}>
            Pick a result (or some of its fields). Nothing is applied until you close this window.
          </Typography>
        )}
        {/* Book info bar — click to enlarge cover */}
        <Box
          sx={{
            p: 1.5,
            mb: 2,
            border: 1,
            borderColor: 'divider',
            borderRadius: 1,
            bgcolor: 'action.hover',
            cursor: book.cover_url ? 'pointer' : 'default',
            '&:hover': book.cover_url
              ? { borderColor: 'primary.main', bgcolor: 'action.selected' }
              : {},
          }}
          onClick={() => {
            if (book.cover_url) setPreviewCover(book.cover_url);
          }}
        >
          <Stack
            direction="row"
            spacing={2}
            sx={{
              alignItems: 'flex-start',
            }}
          >
            {book.cover_url && (
              <Avatar src={book.cover_url} variant="rounded" sx={{ width: 48, height: 64 }}>
                {book.title?.[0]}
              </Avatar>
            )}
            <Box sx={{ flex: 1, minWidth: 0 }}>
              <Typography
                variant="subtitle1"
                noWrap
                sx={{
                  fontWeight: 'bold',
                }}
              >
                {book.title || 'Untitled'}
              </Typography>
              <Typography
                variant="body2"
                sx={{
                  color: 'text.secondary',
                }}
              >
                {book.author_name || 'Unknown author'}
                {book.narrator ? ` — Narrated by ${book.narrator}` : ''}
              </Typography>
              <Stack
                direction="row"
                spacing={1}
                sx={{
                  flexWrap: 'wrap',
                  mt: 0.5,
                }}
              >
                {book.duration != null && book.duration > 0 && (
                  <Chip
                    label={`${Math.floor(book.duration / 3600)}h ${Math.floor((book.duration % 3600) / 60)}m`}
                    size="small"
                    variant="outlined"
                  />
                )}
                {book.format && (
                  <Chip label={book.format.toUpperCase()} size="small" variant="outlined" />
                )}
                {book.series_name && (
                  <Chip
                    label={`${book.series_name}${book.series_position ? ` #${book.series_position}` : ''}`}
                    size="small"
                    color="info"
                    variant="outlined"
                  />
                )}
                {book.file_size != null && book.file_size > 0 && (
                  <Chip
                    label={
                      book.file_size >= 1073741824
                        ? `${(book.file_size / 1073741824).toFixed(1)} GB`
                        : `${(book.file_size / 1048576).toFixed(0)} MB`
                    }
                    size="small"
                    variant="outlined"
                  />
                )}
                {book.language && <Chip label={book.language} size="small" variant="outlined" />}
              </Stack>
              {book.file_path && (
                <Typography
                  variant="caption"
                  noWrap
                  sx={{
                    color: 'text.secondary',
                    display: 'block',
                    mt: 0.5,
                  }}
                >
                  {book.file_path.split('/').slice(-2).join('/')}
                </Typography>
              )}
            </Box>
          </Stack>
        </Box>

        <TextField
          fullWidth
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          onKeyDown={handleKeyDown}
          placeholder="Search by title, ISBN, or Audible ASIN..."
          sx={{ mt: 1, mb: 1 }}
          slotProps={{
            input: {
              startAdornment: (
                <InputAdornment position="start">
                  <SearchIcon />
                </InputAdornment>
              ),
              endAdornment: (
                <InputAdornment position="end">
                  <IconButton
                    onClick={handleRefresh}
                    disabled={loading}
                    title="Bypass cache — re-fetch from all metadata sources"
                  >
                    <RefreshIcon />
                  </IconButton>
                  <IconButton onClick={handleSearch} disabled={loading}>
                    <SearchIcon />
                  </IconButton>
                </InputAdornment>
              ),
            },
          }}
        />

        <Button
          size="small"
          onClick={() => setShowAdvanced(!showAdvanced)}
          endIcon={showAdvanced ? <ExpandLessIcon /> : <ExpandMoreIcon />}
          sx={{ mb: 1, textTransform: 'none' }}
        >
          Advanced Search
        </Button>
        <Collapse in={showAdvanced}>
          <Stack spacing={1.5} sx={{ mb: 2 }}>
            <TextField
              fullWidth
              size="small"
              value={authorQuery}
              onChange={(e) => setAuthorQuery(e.target.value)}
              onKeyDown={handleKeyDown}
              placeholder="Author name (narrows results)"
              label="Author"
            />
            <TextField
              fullWidth
              size="small"
              value={narratorQuery}
              onChange={(e) => setNarratorQuery(e.target.value)}
              onKeyDown={handleKeyDown}
              placeholder="Narrator name (boosts matching results)"
              label="Narrator"
            />
            <TextField
              fullWidth
              size="small"
              value={seriesQuery}
              onChange={(e) => setSeriesQuery(e.target.value)}
              onKeyDown={handleKeyDown}
              placeholder="Series name (boosts matching series)"
              label="Series"
            />
            <FormControlLabel
              control={
                <Switch
                  size="small"
                  checked={useRerank}
                  onChange={(e) => setUseRerank(e.target.checked)}
                />
              }
              label="AI rerank (higher quality, ~$0.003/search)"
              sx={{ ml: 0 }}
            />
          </Stack>
        </Collapse>

        <Tooltip title="Write applied metadata to audio file tags (MP3/M4B/M4A)">
          <FormControlLabel
            control={
              <Switch
                checked={writeToFiles}
                onChange={(e) => setWriteToFiles(e.target.checked)}
                size="small"
              />
            }
            label={<Typography variant="body2">Write to files</Typography>}
            sx={{ mb: 1 }}
          />
        </Tooltip>

        {loading && (
          <Box sx={{ display: 'flex', justifyContent: 'center', py: 4 }}>
            <CircularProgress />
          </Box>
        )}

        {!loading && (
          <SearchOutcomeNote
            outcome={outcome}
            resultCount={results.length}
            onAnyAuthor={handleAnyAuthor}
          />
        )}

        {!loading && cacheBadge && (
          <Box sx={{ mb: 1 }}>
            <Chip
              size="small"
              color={cacheBadge.fromCache ? (cacheBadge.isFresh ? 'success' : 'warning') : 'info'}
              label={
                cacheBadge.fromCache
                  ? cacheBadge.isFresh
                    ? `Cached${cacheBadge.fetchedAt ? ` (${new Date(cacheBadge.fetchedAt).toLocaleString()})` : ''}`
                    : `Cached — stale${cacheBadge.fetchedAt ? ` (${new Date(cacheBadge.fetchedAt).toLocaleString()})` : ''}, click Refresh for fresh results`
                  : 'Fresh from sources'
              }
              title={
                cacheBadge.fromCache
                  ? 'Click the Refresh icon to re-fetch from sources.'
                  : 'Just fetched from every metadata source.'
              }
            />
          </Box>
        )}
        {!loading && Object.keys(sourcesFailed).length > 0 && (
          <Box sx={{ mb: 2, p: 1.5, bgcolor: 'warning.main', borderRadius: 1, opacity: 0.85 }}>
            <Stack
              direction="row"
              spacing={1}
              sx={{
                alignItems: 'center',
                mb: 0.5,
              }}
            >
              <WarningAmberIcon fontSize="small" sx={{ color: 'warning.contrastText' }} />
              <Typography
                variant="body2"
                sx={{
                  fontWeight: 'bold',
                  color: 'warning.contrastText',
                }}
              >
                {Object.keys(sourcesFailed).length} of {sourcesTried.length} sources failed
              </Typography>
            </Stack>
            {Object.entries(sourcesFailed).map(([source, error]) => (
              <Typography
                key={source}
                variant="caption"
                sx={{ display: 'block', color: 'warning.contrastText' }}
              >
                {source}: {error}
              </Typography>
            ))}
          </Box>
        )}

        {/* Source filter + sort */}
        {!loading &&
          results.length > 0 &&
          (() => {
            const sources = Array.from(new Set(results.map((r) => r.source)));
            return (
              <Stack
                direction="row"
                spacing={0.5}
                sx={{
                  alignItems: 'center',
                  flexWrap: 'wrap',
                  mb: 1,
                }}
              >
                <Chip
                  label="All"
                  size="small"
                  variant={sourceFilter === null ? 'filled' : 'outlined'}
                  onClick={() => setSourceFilter(null)}
                />
                {sources.map((src) => (
                  <Chip
                    key={src}
                    label={`${src} (${results.filter((r) => r.source === src).length})`}
                    size="small"
                    color={SOURCE_COLORS[src] || 'default'}
                    variant={sourceFilter === src ? 'filled' : 'outlined'}
                    onClick={() => setSourceFilter(sourceFilter === src ? null : src)}
                  />
                ))}
                <Box sx={{ flex: 1 }} />
                <Chip
                  label={sortResults === 'score' ? 'Sort: Score' : 'Sort: Source'}
                  size="small"
                  variant="outlined"
                  onClick={() => setSortResults(sortResults === 'score' ? 'source' : 'score')}
                />
              </Stack>
            );
          })()}

        <Stack spacing={2}>
          {results
            .filter((c) => !sourceFilter || c.source === sourceFilter)
            .sort((a, b) =>
              sortResults === 'source' ? a.source.localeCompare(b.source) : rankScoreOf(b) - rankScoreOf(a)
            )
            .map((candidate, idx) => {
              const isStaged = staged?.candidate === candidate;
              const isExpanded = expandedCard === candidate;
              return (
              <Box
                key={idx}
                data-staged={isStaged ? 'true' : undefined}
                sx={{
                  border: isStaged ? 2 : 1,
                  borderColor: isStaged ? 'success.main' : 'divider',
                  borderRadius: 1,
                  p: 2,
                }}
              >
                <Stack
                  direction="row"
                  spacing={2}
                  sx={{
                    alignItems: 'flex-start',
                  }}
                >
                  <Avatar
                    src={candidate.cover_url}
                    variant="rounded"
                    sx={{
                      width: 60,
                      height: 80,
                      cursor: candidate.cover_url ? 'pointer' : 'default',
                      '&:hover': candidate.cover_url ? { opacity: 0.8 } : {},
                    }}
                    onClick={() => {
                      if (candidate.cover_url) setPreviewCover(candidate.cover_url);
                    }}
                  >
                    {candidate.title?.[0] || '?'}
                  </Avatar>
                  <Box sx={{ flex: 1, minWidth: 0 }}>
                    <Typography
                      variant="subtitle1"
                      noWrap
                      sx={{
                        fontWeight: 'bold',
                      }}
                    >
                      {candidate.title}
                    </Typography>
                    <Typography
                      variant="body2"
                      sx={{
                        color: 'text.secondary',
                      }}
                    >
                      {candidate.author}
                      {candidate.year ? ` (${candidate.year})` : ''}
                    </Typography>
                    {candidate.series && (
                      <Typography
                        variant="body2"
                        sx={{
                          color: 'text.secondary',
                        }}
                      >
                        Series: {candidate.series}
                        {candidate.series_position ? ` · Book ${candidate.series_position}` : ''}
                      </Typography>
                    )}
                    {candidate.narrator && (
                      <Typography
                        variant="body2"
                        sx={{
                          color: 'text.secondary',
                        }}
                      >
                        Narrator: {candidate.narrator}
                      </Typography>
                    )}
                    <Stack direction="row" spacing={1} sx={{ mt: 1 }}>
                      <Chip
                        label={candidate.source}
                        size="small"
                        color={SOURCE_COLORS[candidate.source] || 'default'}
                      />
                      <Chip
                        label={`${Math.round(candidate.score * 100)}%`}
                        size="small"
                        variant="outlined"
                      />
                      {candidate.narrator && (
                        <Chip
                          icon={<HeadphonesIcon />}
                          label="Audiobook"
                          size="small"
                          color="info"
                          variant="outlined"
                        />
                      )}
                      {candidate.apply_check?.owner_rejected && (
                        <OwnerRejectedChip
                          bookId={book.id}
                          candidate={candidate}
                          toast={toast}
                          onUnrejected={(c, outcome) =>
                            setResults((prev) => clearUnrejected(prev, c, outcome))
                          }
                        />
                      )}
                      {candidate.apply_check?.asin_conflict && (
                        <Tooltip title={candidate.apply_check.detail ?? ''}>
                          <Chip
                            icon={<WarningAmberIcon />}
                            label="ASIN conflict"
                            size="small"
                            color="error"
                          />
                        </Tooltip>
                      )}
                      {candidate.apply_check?.identity_stale && !candidate.apply_check?.asin_conflict && (
                        <Tooltip title={candidate.apply_check.detail ?? ''}>
                          <Chip
                            icon={<WarningAmberIcon />}
                            label="Fetched for another ASIN"
                            size="small"
                            color="warning"
                            variant="outlined"
                          />
                        </Tooltip>
                      )}
                    </Stack>
                  </Box>
                  <Button
                    variant={isStaged && !staged?.fields ? 'outlined' : 'contained'}
                    color={isStaged && !staged?.fields ? 'success' : 'primary'}
                    size="small"
                    onClick={() => handlePickAll(candidate)}
                  >
                    {isStaged && !staged?.fields ? 'Picked' : 'Pick'}
                  </Button>
                </Stack>

                {/* Expandable field selector */}
                <Box sx={{ mt: 1 }}>
                  <Button
                    size="small"
                    onClick={() => setExpandedCard(isExpanded ? null : candidate)}
                    endIcon={isExpanded ? <ExpandLessIcon /> : <ExpandMoreIcon />}
                  >
                    Select fields...
                  </Button>
                  <Collapse in={isExpanded}>
                    <Box sx={{ mt: 1, pl: 1 }}>
                      {(() => {
                        const visibleFields = candidateFields(candidate);
                        const ticked =
                          fieldSelection.candidate === candidate
                            ? fieldSelection.fields
                            : new Set<string>();
                        return visibleFields.map((field) => {
                          const value = candidateApplyFieldValue(candidate, field);
                          return (
                            <FormControlLabel
                              key={field}
                              control={
                                <Checkbox
                                  checked={ticked.has(field)}
                                  onClick={(e) => {
                                    e.preventDefault();
                                    handleFieldClick(candidate, field, e.shiftKey, visibleFields);
                                  }}
                                  onChange={() => {}}
                                  size="small"
                                />
                              }
                              label={`${humanizeField(field)}: ${value}`}
                            />
                          );
                        });
                      })()}
                      <Box sx={{ mt: 1 }}>
                        <Button
                          variant="outlined"
                          size="small"
                          onClick={() => handleStageSelected(candidate)}
                          disabled={
                            fieldSelection.candidate !== candidate ||
                            fieldSelection.fields.size === 0
                          }
                        >
                          {isStaged && staged?.fields ? 'Re-stage selected' : 'Stage selected'}
                        </Button>
                      </Box>
                    </Box>
                  </Collapse>
                </Box>
              </Box>
              );
            })}
        </Stack>
      </DialogContent>
      <DialogActions>
        <Tooltip title={staged ? 'Discard the staged pick first' : ''}>
          <span>
            <Button color="warning" onClick={handleMarkNoMatch} disabled={!!staged}>
              No Match Found
            </Button>
          </span>
        </Tooltip>
        <Box sx={{ flex: 1 }} />
        {staged ? (
          <>
            <Button onClick={handleDiscardAndClose}>Discard &amp; close</Button>
            <Button variant="contained" onClick={handleClose}>
              Apply {stagedCount} field{stagedCount === 1 ? '' : 's'} &amp; close
            </Button>
          </>
        ) : (
          <Button onClick={handleClose}>Close</Button>
        )}
      </DialogActions>

      {/* ASIN conflict: applying replaces the book's record with another. */}
      <Dialog open={!!asinOverride} onClose={() => setAsinOverride(null)} maxWidth="xs">
        <DialogTitle>Pick over an ASIN conflict?</DialogTitle>
        <DialogContent>
          <Typography variant="body2" sx={{ mb: 1 }}>
            This candidate&apos;s ASIN
            {asinOverride?.candidateAsin ? ` (${asinOverride.candidateAsin})` : ''} is not the
            book&apos;s ({asinOverride?.bookAsin}). Applying it puts another record&apos;s metadata
            on this book.
          </Typography>
          {asinOverride?.detail && (
            <Typography variant="caption" sx={{ color: 'text.secondary' }}>
              {asinOverride.detail}
            </Typography>
          )}
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setAsinOverride(null)}>Cancel</Button>
          <Button color="error" variant="contained" onClick={confirmAsinOverride}>
            Stage anyway
          </Button>
        </DialogActions>
      </Dialog>

      {/* Cover Preview */}
      <Dialog open={!!previewCover} onClose={() => setPreviewCover(null)} maxWidth="sm">
        <Box
          component="img"
          src={previewCover ?? ''}
          alt="Cover preview"
          onClick={() => setPreviewCover(null)}
          sx={{ maxWidth: '100%', maxHeight: '80vh', cursor: 'pointer', display: 'block' }}
        />
      </Dialog>
    </Dialog>
  );
}
