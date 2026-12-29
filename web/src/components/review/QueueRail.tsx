// file: web/src/components/review/QueueRail.tsx
// guid: 4f8c2b96-7a15-4e30-9d82-6b0e5a3c1f74
//
// The left rail: everything that decides WHICH candidates are in front of the
// reviewer, plus a queue overview of the ones that made it through.
//
// PAGINATION, NOT VIRTUALIZATION -- A DELIBERATE CHOICE
//
// PLAN.md calls this a "virtualized candidate list", and the feature inventory
// separately requires pagination with a persisted page size. Those are two
// answers to the same problem and building both means a virtualizer scrolling
// inside a paginator, where the window is already capped.
//
// Pagination wins because it is the one the inventory mandates, it is what the
// persisted `METADATA_REVIEW_PAGE_SIZE` exists to serve, and it caps the list at
// 100 rows -- the size at which a virtualizer starts costing more than it saves.
// If page size ever grows past a few hundred, revisit this; the note is here so
// that is a decision rather than a discovery.
//
// The selection highlight uses `:has(input:checked)` as PLAN.md specifies, so a
// ticked row is styled by the DOM rather than by a second copy of the selection
// state in a class name. jsdom does not evaluate `:has()`, so the test asserts
// the rule is emitted; whether it paints is a visual-harness question -- the
// same split used for the spine's container query.
//
// EVERY SUMMARY CHIP IS A FILTER (owner request 2026-09-27)
//
// A chip used to be a read-out: "11324 unreviewable" with no way to see which
// books those were. Clicking a chip now shows exactly the books it counts --
// the lane pauses every other filter while one is active, so the number on the
// chip is the number of rows in the list. Clicking it again, or "Show all",
// clears it. Orphaned rows (the book is gone) stay count-only: there is no
// book to show.

import {
  Alert,
  Badge,
  Box,
  Button,
  Chip,
  Divider,
  FormControlLabel,
  IconButton,
  InputAdornment,
  MenuItem,
  Pagination,
  Slider,
  Stack,
  Switch,
  TextField,
  Tooltip,
  Typography,
} from '@mui/material';
import type { ReactNode } from 'react';
import ClearIcon from '@mui/icons-material/Clear';
import RefreshIcon from '@mui/icons-material/Refresh';
import HistoryIcon from '@mui/icons-material/History';
import SearchIcon from '@mui/icons-material/Search';
import type { CandidateResult, IdentCounts } from '../../services/api';
import { IdentCountsChips } from './IdentCountsChips';
import {
  DEFAULT_CONFIDENCE,
  PAGE_SIZE_OPTIONS,
  REVIEW_LEVELS,
  REVIEW_LEVEL_LABELS,
  isUnreviewableRow,
  reviewLevelFilters,
  type ChipFilter,
  type MetadataFilters,
  type ReviewLevel,
} from './lanes/useMetadataLane';
import { isDecided, scoreColor, type RowState } from './spine/rowState';
import { SelectionBar } from './SelectionBar';

/** Provider chips, in the inventory's order. */
const PROVIDERS: Array<{ id: string; label: string }> = [
  { id: 'audible', label: 'Audible' },
  { id: 'google_books', label: 'Google Books' },
  { id: 'openlibrary', label: 'Open Library' },
];

/**
 * The nine filter switches.
 *
 * Two of these have tooltips that state BEHAVIOUR rather than describing the
 * control, and they are carried verbatim from the dialog because the
 * information is not recoverable from the code:
 *
 *  - hideMultiBook also removes the hidden books from Apply Selected.
 *  - onlyWithTranscription and onlyTranscriptionMatched are different questions:
 *    "has Whisper data" vs "the score was boosted by it".
 */
const SWITCHES: Array<{ key: keyof MetadataFilters; label: string; help?: string }> = [
  { key: 'hideApplied', label: 'Hide applied' },
  { key: 'hideRejected', label: 'Hide rejected' },
  { key: 'hideSkipped', label: 'Hide skipped' },
  { key: 'hideNoMatch', label: 'Hide no-match' },
  {
    key: 'hideRuntimeDifferences',
    label: 'Hide runtime differences',
    help:
      'Hide every candidate showing the "runtime differs" warning (more than 10 ' +
      "minutes off the book's runtime), any candidate more than 10% off, and any " +
      "candidate longer than the book's files can hold when only some of them were " +
      'measured, all of which the apply gate refuses. Rows with an unknown runtime ' +
      'on either side stay visible. Part of In-depth and Strict review.',
  },
  {
    key: 'hideMultiBook',
    label: 'Hide multi-book matches',
    help:
      'Hide any book that shares a match with another book. Turning this on leaves only ' +
      'the straightforward one-book-one-match rows, and takes the hidden books out of ' +
      'Apply Selected too.',
  },
  {
    key: 'matchLanguage',
    label: 'Match language',
    help: 'Books without a language set still show all candidates.',
  },
  {
    key: 'onlyWithTranscription',
    label: 'Has transcription',
    help: 'Only books with Whisper intro data.',
  },
  {
    key: 'onlyTranscriptionMatched',
    label: 'Transcription matched',
    help: 'Only books whose score was boosted by the transcription — not the same as “has transcription”.',
  },
  {
    key: 'onlyTranscriptionRuntimeFlagged',
    label: 'Transcription needs runtime check',
    help:
      'Only books whose audio intro matched a candidate but whose runtime did not confirm it: ' +
      'a file fragment, a runtime mismatch, or a runtime that could not be compared. ' +
      'Only the candidate shown for each book (its top one) is checked, not the others ' +
      'behind it. The match is not trusted for applying until the runtime agrees.',
  },
];

export interface QueueRailProps {
  loading: boolean;
  rows: CandidateResult[];
  summary: {
    matched: number;
    no_match: number;
    errors: number;
    total: number;
    unreviewable: number;
    stale: number;
    unreviewable_by_cause?: {
      orphaned: number;
      no_candidates: number;
      decode_errors: number;
      identity_stale?: number;
    };
    /**
     * Books already ruled on that have no candidate left to show. Not a backlog
     * and not an error, so they are no longer counted in `unreviewable` — but
     * they are still reported, because a number that belongs to no bucket is a
     * number nobody can act on.
     */
    resolved_no_candidates?: number;
    /** Rows whose last fallback lookup was deferred. */
    deferred?: number;
    /** Rows whose book is outside the Library's default view. */
    outside_view?: number;
    /** In-scope books whose latest outcome in a stage group failed. */
    failed?: Partial<Record<'search' | 'apply' | 'files', number>>;
    /**
     * Identification state counts over the Library's default view; each one
     * links to the Library with that `ident:` search. Absent from an older
     * server.
     */
    ident_counts?: IdentCounts;
  };
  sourceCounts: Record<string, number>;
  filters: MetadataFilters;
  setFilters: (patch: Partial<MetadataFilters>) => void;
  /** Why the Title filter is not a valid regex, shown under the field. */
  titleFilterError?: string | null;
  reviewLevel: ReviewLevel;
  setReviewLevel: (level: ReviewLevel) => void;
  /** True when a switch was flipped by hand after the level was picked. */
  levelCustomised?: boolean;
  /** How many rows Hide runtime differences is hiding right now. */
  runtimeHiddenCount?: number;
  /**
   * The server could not read the books' Rejected marks for this page, so a
   * row without the Rejected badge is not known to be one you never rejected.
   */
  ownerRejectionsUnavailable?: boolean;
  /** The chip whose books the list is showing, or null. */
  chipFilter?: ChipFilter | null;
  /** Toggle a chip's filter. Optional: without it the chips are read-outs. */
  onToggleChip?: (chip: ChipFilter) => void;
  onClearChip?: () => void;
  page: number;
  totalPages: number;
  pageSize: number;
  setPage: (p: number) => void;
  setPageSize: (n: number) => void;
  filteredCount: number;
  rowState: (id: string) => RowState | undefined;
  isSelected: (id: string) => boolean;
  onToggleSelect: (id: string) => void;
  /**
   * Select or deselect every row on this page at once. Optional: without it
   * the list has no select-all box. Selecting thousands of no-candidate books
   * one checkbox at a time is not a workflow.
   */
  onSelectPage?: (ids: string[], selected: boolean) => void;
  /**
   * Gmail's pattern: once the whole page is ticked, offer every book the view
   * matches across all pages. The lane holds only the current page, so this
   * fetches the matching ids, ids only.
   */
  onSelectAllMatching?: () => void;
  onClearSelection?: () => void;
  allMatchingSelected?: boolean;
  selectedCount?: number;
  onRefresh: () => void;
  /**
   * Refetch every stale row in the library, not just the ones on this page.
   * Optional so the rail still renders without a refetch path wired up; when
   * absent the stale chip stays a plain read-out, which is what it was before.
   */
  onRefetchStale?: () => void;
  /** Refetch one row. */
  onRefetchRow?: (bookId: string) => void;
  /**
   * Raised when the reviewer wants to search for this book with a query they
   * type themselves.
   *
   * Distinct from onRefetchRow, which re-runs the AUTOMATIC fetch using the
   * book's own tags. That is exactly what already failed on a no_match row: if
   * the tags are wrong -- an author field holding a release-group tag or a book
   * title -- refetching asks the same bad question again and gets the same
   * answer. A human-supplied query is the only thing that moves those rows.
   */
  onSearchRow?: (bookId: string) => void;
  /** Disables both refetch affordances while a request is in flight. */
  refetching?: boolean;
}

/**
 * Describe WHY rows are unreviewable, not just how many.
 *
 * The causes call for opposite remedies -- a row whose book is gone can only be
 * reaped, a row with no stored candidate can be refetched -- so a reader given
 * only the total has no way to tell which they are looking at. On production
 * that total read 8,532 and said nothing about the 3,354/5,178 split inside it.
 *
 * A server that does not send the breakdown falls back to naming the causes
 * without counting them, which is exactly what this tooltip said before.
 */
/**
 * How old a cached candidate is, in whole days, or null when the row carries no
 * usable timestamp.
 *
 * Null rather than a guess: the row already knows it is stale from `is_fresh`,
 * and an invented age is worse than an unspecified one.
 */
export function daysSince(iso?: string): number | null {
  if (!iso) return null;
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return null;
  return Math.max(0, Math.floor((Date.now() - t) / 86_400_000));
}

/** Tooltip for the per-row stale marker. */
export function staleRowTitle(fetchedAt?: string): string {
  const days = daysSince(fetchedAt);
  const age = days === null ? 'more than 30 days ago' : `${days.toLocaleString()} days ago`;
  return `Fetched ${age} \u2014 the source may have changed since. Refetch to be sure.`;
}

export function unreviewableReason(byCause?: {
  orphaned: number;
  no_candidates: number;
  decode_errors: number;
  identity_stale?: number;
}): string {
  if (!byCause) {
    return 'Cache entries with no candidate stored, or whose book no longer exists. Nothing here can be reviewed.';
  }
  const parts: string[] = [];
  if (byCause.orphaned > 0) {
    parts.push(
      `${byCause.orphaned.toLocaleString()} whose book no longer exists \u2014 only a cleanup pass clears these`
    );
  }
  if (byCause.no_candidates > 0) {
    parts.push(
      `${byCause.no_candidates.toLocaleString()} with no candidate stored \u2014 a refetch would fill these in`
    );
  }
  if (byCause.decode_errors > 0) {
    parts.push(`${byCause.decode_errors.toLocaleString()} whose stored candidate will not decode`);
  }
  if ((byCause.identity_stale ?? 0) > 0) {
    parts.push(
      `${(byCause.identity_stale ?? 0).toLocaleString()} retitled since their search \u2014 the candidate fetch replaces these`
    );
  }
  if (parts.length === 0) return 'Nothing here can be reviewed.';
  return `Nothing here can be reviewed: ${parts.join('; ')}.`;
}

/** What turning on this level does, for the slider stop's tooltip. */
function reviewLevelDescription(level: ReviewLevel): string {
  if (level === 'off')
    return `No preset: minimum match score ${DEFAULT_CONFIDENCE}, nothing extra hidden.`;
  const f = reviewLevelFilters(level);
  const parts = [
    `Minimum match score ${f.confidenceThreshold}`,
    'hide skipped',
    'hide multi-book matches',
  ];
  if (f.hideRuntimeDifferences) parts.push('hide runtime differences');
  if (f.onlyWithTranscription) parts.push('only books with a transcription');
  if (f.onlyTranscriptionMatched) parts.push('only transcription-matched');
  return `${REVIEW_LEVEL_LABELS[level]}: ${parts.join(', ')}.`;
}

/** Tooltip for the match-score threshold: why numbers above 100 are normal. */
const MATCH_SCORE_HELP =
  'Scores add up evidence from several signals; 100 \u2248 one strong signal agreeing, so values above 100 are normal.';

/** Human label for the active chip, for the "showing" banner. */
const CHIP_LABELS: Record<ChipFilter, string> = {
  matched: 'matched',
  no_match: 'no match',
  total: 'reviewable',
  errors: 'error',
  no_candidates: 'no-candidate',
  resolved_no_candidates: 'resolved, no-candidate',
  identity_stale: 'retitled, awaiting refetch',
  stale: 'stale',
  deferred: 'deferred',
  outside_view: 'outside the library view',
  failed_search: 'search-failed',
  failed_apply: 'apply-failed',
  failed_files: 'file-write-failed',
};

/**
 * The per-stage-group "failed" chips (the outcome ledger, internal/outcomes):
 * a book is counted when its LATEST outcome at a stage of the group is a failure,
 * so a later success clears it.
 */
const FAILED_CHIPS: ReadonlyArray<{
  chip: ChipFilter;
  group: 'search' | 'apply' | 'files';
  label: string;
  help: string;
}> = [
  {
    chip: 'failed_search',
    group: 'search',
    label: 'search failed',
    help: 'whose last metadata search failed (a provider error, a rate limit or an empty result).',
  },
  {
    chip: 'failed_apply',
    group: 'apply',
    label: 'apply failed',
    help: 'whose last apply was refused or failed (the certainty gate, a stale candidate or a database error).',
  },
  {
    chip: 'failed_files',
    group: 'files',
    label: 'file write failed',
    help: 'whose last tag write, cover embed, read-back check or rename failed.',
  },
];

/** A captioned block of rail chips. */
function RailGroup({
  title,
  action,
  children,
}: {
  title: string;
  action?: ReactNode;
  children: ReactNode;
}) {
  return (
    <Box component="section" aria-label={title}>
      <Stack direction="row" sx={{ alignItems: 'center', justifyContent: 'space-between' }}>
        <Typography variant="overline" color="text.secondary" sx={{ lineHeight: 1.8 }}>
          {title}
        </Typography>
        {action}
      </Stack>
      <Stack direction="row" spacing={0.5} useFlexGap sx={{ flexWrap: 'wrap', alignItems: 'center' }}>
        {children}
      </Stack>
    </Box>
  );
}

export function QueueRail({
  loading,
  rows,
  summary,
  sourceCounts,
  filters,
  setFilters,
  titleFilterError = null,
  reviewLevel,
  setReviewLevel,
  levelCustomised = false,
  runtimeHiddenCount = 0,
  ownerRejectionsUnavailable = false,
  chipFilter = null,
  onToggleChip,
  onClearChip,
  page,
  totalPages,
  pageSize,
  setPage,
  setPageSize,
  filteredCount,
  rowState,
  isSelected,
  onToggleSelect,
  onSelectPage,
  onSelectAllMatching,
  onClearSelection,
  allMatchingSelected = false,
  selectedCount = 0,
  onRefresh,
  onRefetchStale,
  onRefetchRow,
  onSearchRow,
  refetching = false,
}: QueueRailProps) {
  // A chip's props when it filters: clickable, highlighted while active, and
  // pressed-state exposed to assistive tech. Without onToggleChip the chips
  // stay read-outs, which is what they were.
  const chipProps = (chip: ChipFilter, count: number) =>
    onToggleChip
      ? {
          clickable: true,
          onClick: () => onToggleChip(chip),
          variant: chipFilter === chip ? ('filled' as const) : ('outlined' as const),
          'aria-pressed': chipFilter === chip,
          'aria-label': `Show the ${count.toLocaleString()} ${CHIP_LABELS[chip]} books`,
          'data-testid': `chip-${chip}`,
        }
      : { variant: 'outlined' as const, 'data-testid': `chip-${chip}` };
  const byCause = summary.unreviewable_by_cause;
  const levelIndex = Math.max(0, REVIEW_LEVELS.indexOf(reviewLevel));
  return (
    <Box
      data-testid="queue-rail"
      component="aside"
      aria-label="Review queue and filters"
      sx={{
        display: 'flex',
        flexDirection: 'column',
        minHeight: 0,
        borderRight: 1,
        borderColor: 'divider',
        bgcolor: 'background.paper',
      }}
    >
      <Stack spacing={1.5} sx={{ p: 1.5, overflowY: 'auto' }}>
        {/* Summary chips, grouped by what they ask of the reviewer. Every
            chip with books behind it is a filter. The groups are layout only:
            each chip keeps its own count, tooltip and filter. */}
        <RailGroup title="Needs review" action={
          <Tooltip title="Reload the review set">
            <IconButton size="small" onClick={onRefresh} aria-label="Refresh review set">
              <RefreshIcon fontSize="small" />
            </IconButton>
          </Tooltip>
        }>
          <Chip
            size="small"
            color="success"
            label={`${summary.matched.toLocaleString()} matched`}
            {...chipProps('matched', summary.matched)}
          />
          {byCause && byCause.no_candidates > 0 && (
            <Tooltip title="Nobody has ruled on these books and no candidate is stored for them. Select them and use Search again to ask the providers with each book's title and author.">
              <Chip
                size="small"
                color="warning"
                label={`${byCause.no_candidates.toLocaleString()} no candidates`}
                {...chipProps('no_candidates', byCause.no_candidates)}
              />
            </Tooltip>
          )}
          {byCause && (byCause.identity_stale ?? 0) > 0 && (
            <Tooltip title="Nobody has ruled on these books, and they were retitled or re-credited after their candidates were fetched, so those candidates answer the old title. They are not offered for review; the candidate fetch searches the current title and replaces them.">
              <Chip
                size="small"
                color="warning"
                label={`${(byCause.identity_stale ?? 0).toLocaleString()} retitled, awaiting refetch`}
                {...chipProps('identity_stale', byCause.identity_stale ?? 0)}
              />
            </Tooltip>
          )}
          {summary.stale > 0 && (
            // Stale rows ARE reviewable (and the no-candidate ones refetchable)
            // -- this is a caveat on age, not a shortfall. The chip shows the
            // stale books; refetching them all is the button beside it, so
            // looking at them no longer starts thousands of provider calls.
            <Tooltip
              title={
                `${summary.stale.toLocaleString()} books were last searched more than 30 days ago ` +
                '(not counted: books you marked no match, and books with no usable title to search for, ' +
                'since a refetch never searches either). ' +
                'They are still reviewable, but the source may have changed since. Click to see them.'
              }
            >
              <Chip
                size="small"
                color="warning"
                icon={<HistoryIcon fontSize="small" />}
                label={`${summary.stale.toLocaleString()} stale`}
                {...chipProps('stale', summary.stale)}
              />
            </Tooltip>
          )}
          {summary.stale > 0 && onRefetchStale && (
            <Tooltip title="Refetch every stale book from the providers.">
              {/* A disabled button does not fire the events Tooltip needs. */}
              <Box component="span" sx={{ display: 'inline-flex' }}>
                <IconButton
                  size="small"
                  color="warning"
                  disabled={refetching}
                  onClick={onRefetchStale}
                  aria-label={`Refetch ${summary.stale.toLocaleString()} stale books`}
                >
                  <RefreshIcon fontSize="small" />
                </IconButton>
              </Box>
            </Tooltip>
          )}
          {summary.errors > 0 && (
            // Errors get their OWN chip, not a line buried in the unreviewable
            // tooltip. A stored candidate that will not decode is a broken row
            // someone has to repair; a book the providers simply have nothing
            // for is normal and needs no attention at all.
            <Tooltip title="Cache rows whose stored candidate will not decode. These are broken, not merely unmatched — a search again is the usual repair.">
              <Chip
                size="small"
                color="error"
                label={`${summary.errors.toLocaleString()} errors`}
                {...chipProps('errors', summary.errors)}
              />
            </Tooltip>
          )}
        </RailGroup>
        {FAILED_CHIPS.some(({ group }) => (summary.failed?.[group] ?? 0) > 0) && (
          <RailGroup title="Failed">
          {FAILED_CHIPS.map(({ chip, group, label, help }) => {
            const n = summary.failed?.[group] ?? 0;
            if (n <= 0) return null;
            return (
              <Tooltip key={chip} title={`${n.toLocaleString()} books ${help} Open a book's History section for the reason. Click to see them.`}>
                <Chip
                  size="small"
                  color="error"
                  label={`${n.toLocaleString()} ${label}`}
                  {...chipProps(chip, n)}
                />
              </Tooltip>
            );
          })}
          </RailGroup>
        )}
        <RailGroup title="Waiting or done">
          {Boolean(summary.deferred) && (
            <Tooltip
              title={
                `${(summary.deferred ?? 0).toLocaleString()} books the providers had no usable match for, ` +
                'whose next fallback lookup (Google Books) was put off: the daily lookup budget was spent ' +
                'or the provider was held. The scheduled fetch asks again on a later day. Click to see them.'
              }
            >
              <Chip
                size="small"
                color="info"
                label={`${(summary.deferred ?? 0).toLocaleString()} deferred`}
                {...chipProps('deferred', summary.deferred ?? 0)}
              />
            </Tooltip>
          )}
          <Chip
            size="small"
            label={`${summary.no_match.toLocaleString()} no match`}
            {...chipProps('no_match', summary.no_match)}
          />
          {Boolean(summary.resolved_no_candidates) && (
            <Tooltip
              title={`${(summary.resolved_no_candidates ?? 0).toLocaleString()} books already matched or marked no-match whose stored candidate is gone. Nothing to do — they are counted here rather than as a backlog.`}
            >
              <Chip
                size="small"
                label={`${(summary.resolved_no_candidates ?? 0).toLocaleString()} resolved, no candidate`}
                {...chipProps('resolved_no_candidates', summary.resolved_no_candidates ?? 0)}
              />
            </Tooltip>
          )}
          {Boolean(summary.outside_view) && (
            <Tooltip
              title={
                `${(summary.outside_view ?? 0).toLocaleString()} books with candidates that are outside the ` +
                "Library's default view (trashed, merged into another book, quarantined, or not the primary version). They are not in " +
                'the counts beside this chip, so those match the Library. Nothing is deleted. Click to see them.'
              }
            >
              <Chip
                size="small"
                label={`${(summary.outside_view ?? 0).toLocaleString()} outside library view`}
                {...chipProps('outside_view', summary.outside_view ?? 0)}
              />
            </Tooltip>
          )}
          {byCause && byCause.orphaned > 0 && (
            // Count-only on purpose: the book these rows point at no longer
            // exists, so there is nothing to list.
            <Tooltip title="Cache rows whose book no longer exists. There is no book to show — only a cleanup pass clears these.">
              <Chip
                size="small"
                variant="outlined"
                label={`${byCause.orphaned.toLocaleString()} orphaned`}
                data-testid="chip-orphaned"
              />
            </Tooltip>
          )}
          {!byCause && summary.unreviewable > 0 && (
            // An older server sends no per-cause split, so there is no bucket
            // to filter by: the total stays a read-out.
            <Tooltip title={unreviewableReason(summary.unreviewable_by_cause)}>
              <Chip
                size="small"
                variant="outlined"
                color="warning"
                label={`${summary.unreviewable} unreviewable`}
              />
            </Tooltip>
          )}
          <Chip
            size="small"
            label={`${summary.total.toLocaleString()} total`}
            {...chipProps('total', summary.total)}
          />
        </RailGroup>

        {summary.ident_counts && <IdentCountsChips counts={summary.ident_counts} />}

        {ownerRejectionsUnavailable && (
          <Alert severity="warning" data-testid="owner-rejections-unavailable">
            The books you rejected could not be loaded, so no row on this page shows a Rejected
            badge. A rejected candidate is still refused when you apply it. Reload the review set
            to try again.
          </Alert>
        )}

        {chipFilter && (
          <Alert
            severity="info"
            data-testid="chip-filter-banner"
            action={
              onClearChip && (
                <Button color="inherit" size="small" onClick={onClearChip}>
                  Show all
                </Button>
              )
            }
          >
            {
              // The count is the server's total for the list on screen. While
              // the next page is loading it is still the PREVIOUS list's, so
              // it is not shown as the number of books this view holds.
              loading
                ? `Loading the ${CHIP_LABELS[chipFilter]} books…`
                : `Showing the ${filteredCount.toLocaleString()} ${CHIP_LABELS[chipFilter]} books${
                    filters.titleFilter && !titleFilterError
                      ? ` matching title ${filters.titleFilter}`
                      : ''
                  }. Other filters are paused.`
            }
          </Alert>
        )}

        {/* Review level: four cumulative stops (owner ruling 2026-09-27). */}
        <Box sx={{ px: 1 }}>
          <Typography variant="caption" color="text.secondary" id="review-level-label">
            Review level: {REVIEW_LEVEL_LABELS[reviewLevel]}
            {levelCustomised ? ' (switches changed)' : ''}
          </Typography>
          <Slider
            size="small"
            min={0}
            max={REVIEW_LEVELS.length - 1}
            step={1}
            value={levelIndex}
            marks={REVIEW_LEVELS.map((l, i) => ({
              value: i,
              label: (
                <Tooltip title={reviewLevelDescription(l)}>
                  <span>{l === 'off' ? 'Off' : REVIEW_LEVEL_LABELS[l].replace(' review', '')}</span>
                </Tooltip>
              ),
            }))}
            onChange={(_, v) => {
              const next = REVIEW_LEVELS[v as number];
              if (next && next !== reviewLevel) setReviewLevel(next);
            }}
            getAriaValueText={(v) => REVIEW_LEVEL_LABELS[REVIEW_LEVELS[v] ?? 'off']}
            slotProps={{ input: { 'aria-label': 'Review level' } }}
          />
          {filters.hideRuntimeDifferences && runtimeHiddenCount > 0 && !chipFilter && (
            <Typography variant="caption" color="text.secondary" data-testid="runtime-hidden-count">
              {runtimeHiddenCount.toLocaleString()} hidden by runtime differences
            </Typography>
          )}
        </Box>

        <TextField
          size="small"
          fullWidth
          label="Title filter"
          value={filters.titleFilter}
          onChange={(e) => setFilters({ titleFilter: e.target.value })}
          // Same grammar as title: in the Library search bar (queryGrammar.ts).
          placeholder="text, a*, /regex/"
          // An invalid pattern filters nothing; say so rather than leave the
          // reviewer to guess why the list did not narrow. The message names
          // the token and the reason (e.g. RE2 has no lookahead).
          error={!!titleFilterError}
          helperText={titleFilterError ?? undefined}
          slotProps={{
            input: {
              endAdornment: filters.titleFilter ? (
                <InputAdornment position="end">
                  <IconButton
                    size="small"
                    aria-label="Clear title filter"
                    onClick={() => setFilters({ titleFilter: '' })}
                  >
                    <ClearIcon fontSize="small" />
                  </IconButton>
                </InputAdornment>
              ) : null,
            },
          }}
        />

        {/* Provider filter, with per-provider counts. */}
        <Stack direction="row" spacing={0.5} useFlexGap sx={{ flexWrap: 'wrap' }}>
          <Chip
            size="small"
            label="All"
            color={filters.sourceFilter === null ? 'primary' : 'default'}
            onClick={() => setFilters({ sourceFilter: null })}
          />
          {PROVIDERS.map((p) => (
            <Chip
              key={p.id}
              size="small"
              label={`${p.label} (${sourceCounts[p.id] ?? 0})`}
              color={filters.sourceFilter === p.id ? 'primary' : 'default'}
              onClick={() =>
                setFilters({ sourceFilter: filters.sourceFilter === p.id ? null : p.id })
              }
            />
          ))}
        </Stack>

        {/*
          A match SCORE, not a confidence percentage. Candidate scores are
          additive sums of evidence (internal/metafetch/score_breakdown.go) and
          routinely exceed 1.0, so 190 is a real threshold on that scale --
          "190%" was both the wrong unit and the wrong word. The stored filter
          value is unchanged; only how it reads.
        */}
        <Box>
          <Tooltip title={MATCH_SCORE_HELP} placement="right">
            <Typography variant="caption" color="text.secondary" data-testid="match-score-label">
              Min match score: {filters.confidenceThreshold}
            </Typography>
          </Tooltip>
          <Slider
            size="small"
            min={0}
            max={300}
            value={filters.confidenceThreshold}
            onChange={(_, v) => setFilters({ confidenceThreshold: v as number })}
            aria-label="Minimum match score"
          />
        </Box>

        <Divider />

        <Box>
          {SWITCHES.map((s) => {
            const control = (
              <FormControlLabel
                key={s.key}
                control={
                  <Switch
                    size="small"
                    checked={Boolean(filters[s.key])}
                    onChange={(e) => setFilters({ [s.key]: e.target.checked })}
                    slotProps={{ input: { 'aria-label': s.label } }}
                  />
                }
                label={<Typography variant="body2">{s.label}</Typography>}
                sx={{ display: 'flex' }}
              />
            );
            return s.help ? (
              <Tooltip key={s.key} title={s.help} placement="right">
                <Box>{control}</Box>
              </Tooltip>
            ) : (
              control
            );
          })}
        </Box>

        <Divider />

        <TextField
          select
          size="small"
          label="Per page"
          value={pageSize}
          onChange={(e) => setPageSize(Number(e.target.value))}
          slotProps={{ htmlInput: { 'aria-label': 'Results per page' } }}
        >
          {PAGE_SIZE_OPTIONS.map((n) => (
            <MenuItem key={n} value={n}>
              {n}
            </MenuItem>
          ))}
        </TextField>
      </Stack>

      <Divider />

      {/* The queue itself. */}
      <Box sx={{ flex: 1, minHeight: 0, overflowY: 'auto' }}>
        <Box sx={{ px: 1.5, py: 1, display: 'flex', flexDirection: 'column', gap: 0.5 }}>
          <Typography variant="caption" color="text.secondary">
            {loading ? 'Loading…' : `${filteredCount} shown`}
          </Typography>
          {/* Always rendered, rows or not: see SelectionBar. */}
          {onSelectPage && onSelectAllMatching && onClearSelection && (
            <SelectionBar
              pageIds={rows.map((r) => r.book.id)}
              matchingCount={filteredCount}
              selectedCount={selectedCount}
              allMatchingSelected={allMatchingSelected}
              isSelected={isSelected}
              onSelectPage={onSelectPage}
              onSelectAllMatching={onSelectAllMatching}
              onClearSelection={onClearSelection}
              disabled={loading}
            />
          )}
        </Box>
        <Box
          component="ul"
          data-testid="queue-list"
          sx={{
            listStyle: 'none',
            m: 0,
            p: 0,
            // PLAN.md's `:has(input:checked)`: the ticked row is styled from the
            // DOM rather than from a duplicate copy of the selection state.
            '& li:has(input:checked)': {
              bgcolor: 'action.selected',
            },
          }}
        >
          {rows.map((r) => {
            const state = rowState(r.book.id);
            return (
              <Box
                component="li"
                key={r.book.id}
                sx={{
                  display: 'flex',
                  alignItems: 'center',
                  gap: 1,
                  px: 1.5,
                  py: 0.75,
                  borderBottom: 1,
                  borderColor: 'divider',
                  opacity: isDecided(state) ? 0.55 : 1,
                }}
              >
                <input
                  type="checkbox"
                  checked={isSelected(r.book.id)}
                  onChange={() => onToggleSelect(r.book.id)}
                  aria-label={`Select ${r.book.title}`}
                />
                <Box sx={{ minWidth: 0, flex: 1 }}>
                  <Typography variant="body2" noWrap title={r.book.title}>
                    {r.book.title}
                  </Typography>
                  {r.candidate ? (
                    <Typography variant="caption" color="text.secondary" noWrap>
                      {r.candidate.title}
                    </Typography>
                  ) : isUnreviewableRow(r) ? (
                    <Typography
                      variant="caption"
                      color="text.secondary"
                      noWrap
                      sx={{ display: 'block' }}
                    >
                      {r.status === 'decode_error'
                        ? 'candidate will not decode'
                        : r.status === 'identity_stale'
                          ? 'retitled since its search'
                          : 'no candidate'}
                      {r.book.author ? ` \u00b7 ${r.book.author}` : ''}
                    </Typography>
                  ) : null}
                </Box>
                {/* Only on rows the automatic fetch could not match. A
                    matched row already has a candidate to review, and offering
                    a manual search there invites re-litigating a decision the
                    reviewer has not made yet. */}
                {(r.status === 'no_match' || isUnreviewableRow(r)) && onSearchRow && (
                  <Tooltip title="No match was found automatically. Search with your own title and author.">
                    <IconButton
                      size="small"
                      aria-label={`Search metadata for ${r.book.title}`}
                      onClick={(e) => {
                        e.stopPropagation();
                        onSearchRow(r.book.id);
                      }}
                    >
                      <SearchIcon fontSize="small" />
                    </IconButton>
                  </Tooltip>
                )}
                {/* The owner rejected this candidate: every apply button
                    refuses it server-side, so say so on the row rather than
                    let an apply come back blocked with no visible reason. */}
                {r.owner_rejected === true && (
                  <Tooltip title="You rejected this candidate for this book. It will not be applied by any button; un-reject it to apply it.">
                    <Chip
                      size="small"
                      color="error"
                      variant="outlined"
                      label="Rejected"
                      data-testid={`owner-rejected-${r.book.id}`}
                      aria-label={`Candidate for ${r.book.title} was rejected by you`}
                    />
                  </Tooltip>
                )}
                {/* Explicitly false, not falsy: a row with no age is not a
                    stale row, and marking it as one would be a claim the
                    payload never made. */}
                {r.is_fresh === false &&
                  (onRefetchRow ? (
                    <Tooltip title={`${staleRowTitle(r.fetched_at)} Click to refetch this book.`}>
                      <IconButton
                        size="small"
                        disabled={refetching}
                        aria-label={`Refetch metadata for ${r.book.title}`}
                        onClick={(e) => {
                          // Defensive, and currently a no-op: the row Box has no
                          // onClick, so selection is driven only by the checkbox
                          // above. Kept because this button sits inside the row's
                          // bounds, and the day the row becomes clickable the
                          // failure would be silent -- refetching a book would
                          // also select it.
                          e.stopPropagation();
                          onRefetchRow(r.book.id);
                        }}
                      >
                        <HistoryIcon fontSize="small" color="warning" />
                      </IconButton>
                    </Tooltip>
                  ) : (
                    <Tooltip title={staleRowTitle(r.fetched_at)}>
                      <Box
                        component="span"
                        sx={{ display: 'flex' }}
                        aria-label={staleRowTitle(r.fetched_at)}
                      >
                        <HistoryIcon fontSize="small" color="warning" />
                      </Box>
                    </Tooltip>
                  ))}
                {r.candidate && (
                  <Chip
                    size="small"
                    color={scoreColor(r.candidate.score)}
                    // Unitless match score, the same number the threshold uses.
                    label={`${Math.round(r.candidate.score * 100)}`}
                  />
                )}
              </Box>
            );
          })}
        </Box>
      </Box>

      <Divider />
      <Box sx={{ p: 1, display: 'flex', justifyContent: 'center' }}>
        <Badge color="primary" badgeContent={0} invisible>
          <Pagination
            size="small"
            count={totalPages}
            page={page}
            onChange={(_, p) => setPage(p)}
            siblingCount={0}
          />
        </Badge>
      </Box>
    </Box>
  );
}
