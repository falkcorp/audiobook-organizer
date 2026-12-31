// file: web/src/components/review/RepairsPanel.tsx
// guid: 9c4f1a73-2e58-4b06-a9d1-6e3b8c7f0d52

/**
 * The repairs lane's surface: a rail of fixers and the selected fixer's trial.
 *
 * Every state the lane can be in renders differently, on purpose -- this
 * codebase has shipped pages where a failed request, an empty result and a hung
 * request looked the same:
 *
 *   fixer list loading / failed / empty (no fixers registered)
 *   no trial yet / trial running / trial failed
 *   rows loading / rows failed / zero rows for the tab / rows
 *   apply running / apply failed / apply result (with a preview called out)
 *
 * Owner rows (`owner_applicable`) are skipped rows only the owner applies,
 * one at a time, from their own "Apply (owner)" button: they never get a
 * checkbox, "Select page" or "Apply all" never reach them, and the server
 * honours the request only for the owner's interactive sign-in.
 *
 * Applying during a library scan is allowed: the server pauses the scan briefly
 * while it writes. The copy says exactly that and never that anything is
 * blocked.
 *
 * The rail lists the fixers in the order the server sends them, under one
 * header per group (`group` / `group_title`): a header is drawn wherever the
 * group changes and the list is never re-sorted here, so the order lives in one
 * place (internal/repairs). Each entry shows the title, "Preview only" / "API
 * only" badges and the one-line `summary`; the long description, with its safety
 * warnings, is in the header. An API-only fixer (its plan needs params only the
 * API takes) has a disabled Run trial button with the reason as its tooltip and
 * in the empty state; its existing plans stay readable and applicable.
 *
 * The rail is resizable (drag the divider, or focus it and use the arrow keys)
 * and its width is remembered per browser. Fixer descriptions are clamped in
 * the rail and collapsed in the header behind "More"; the expanded state is
 * remembered too. Both are per-viewer conveniences, so storage failures fall
 * back to the defaults.
 *
 * The rows render in the workspace's three view modes (2026-10-08): compact
 * is one line per row that opens for detail (repairs/RepairsCompactView),
 * two-column is a card per row with book metadata and files
 * (repairs/RepairsDetailsView), and candidates groups the page's rows by fix
 * (repairs/RepairsGroupedView).
 */

import { Fragment, useCallback, useRef, useState, type MouseEvent, type ReactNode } from 'react';
import {
  Alert,
  AlertTitle,
  Box,
  Button,
  type ButtonProps,
  Chip,
  CircularProgress,
  LinearProgress,
  List,
  ListItemButton,
  ListSubheader,
  Stack,
  Tab,
  TablePagination,
  Tabs,
  Tooltip,
  Typography,
} from '@mui/material';
import RefreshIcon from '@mui/icons-material/Refresh';
import type { RepairFixer, RepairOpRef } from '../../services/api';
import { AudibleExportDialog } from './repairs/AudibleExportDialog';
import {
  REPAIRS_PAGE_SIZES,
  applySeverity,
  summarizeApply,
  summarizeAppliedRows,
  trialBlocksApply,
  RETIRED_REPAIR_FIXER_IDS,
  type RepairTrialState,
  type RepairsLane,
} from './lanes/useRepairsLane';
import type { SpineViewMode } from './spine/viewMode';
import { classLabel, flagFilter, flagLabel, isFlagFilter, isSkippedFilter } from './repairs/rowHelpers';
import { RepairsCompactView } from './repairs/RepairsCompactView';
import { RepairsDetailsView } from './repairs/RepairsDetailsView';
import { RepairsGroupedView } from './repairs/RepairsGroupedView';

export interface RepairsPanelProps {
  repairs: RepairsLane;
  /**
   * The workspace's view toggle: compact = Compact rows, two-column =
   * Details, candidates = Grouped by fix.
   */
  viewMode?: SpineViewMode;
}

/** "3 h ago" style age. Coarse on purpose: this is a freshness hint. */
export function ageOf(iso: string | undefined, now = Date.now()): string {
  if (!iso) return 'unknown time';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return 'unknown time';
  const s = Math.max(0, Math.round((now - t) / 1000));
  if (s < 60) return 'just now';
  const m = Math.round(s / 60);
  if (m < 60) return `${m} min ago`;
  const h = Math.round(m / 60);
  if (h < 48) return `${h} h ago`;
  return `${Math.round(h / 24)} days ago`;
}

function sumCounts(m: Record<string, number> | undefined): number {
  return Object.values(m ?? {}).reduce((a, b) => a + b, 0);
}

function planSummary(lp: RepairOpRef | undefined, trial: RepairTrialState | undefined): string {
  if (trial?.phase === 'running') return trial.afterApply ? 'Refreshing after apply…' : 'Trial running…';
  if (trial?.phase === 'failed') return 'Last trial failed';
  if (!lp) return 'No trial yet';
  if (lp.status === 'completed') {
    return `Trial ${ageOf(lp.completed_at ?? lp.queued_at)} · ${lp.applicable ?? 0} applicable of ${lp.total ?? 0}`;
  }
  if (lp.status === 'queued' || lp.status === 'running') return 'Trial running…';
  return `Last trial ${lp.status}`;
}

function applySummary(la: RepairOpRef | undefined): string | null {
  if (!la) return null;
  if (!la.by_outcome) return `Last apply ${la.status} ${ageOf(la.completed_at ?? la.queued_at)}`;
  const o = la.by_outcome;
  const parts = [
    la.dry_run ? `would apply ${o.would_apply ?? 0}` : `applied ${o.applied ?? 0}`,
  ];
  if (o.changed_since_plan) parts.push(`changed ${o.changed_since_plan}`);
  if (o.failed) parts.push(`failed ${o.failed}`);
  if (o.retry_later) parts.push(`retry later ${o.retry_later}`);
  if (o.canceled_skipped) parts.push(`canceled before finishing ${o.canceled_skipped}`);
  return `Last apply ${ageOf(la.completed_at ?? la.queued_at)}${la.dry_run ? ' (preview)' : ''}: ${parts.join(', ')}`;
}

const RAIL_WIDTH_KEY = 'repairs.railWidth';
const DESC_OPEN_KEY = 'repairs.descriptionOpen';
const RAIL_MIN = 200;
const RAIL_MAX = 640;
const RAIL_DEFAULT = 320;
const RAIL_KEY_STEP = 24;

function readStored(key: string): string | null {
  try {
    return window.localStorage.getItem(key);
  } catch {
    return null;
  }
}

function writeStored(key: string, value: string) {
  try {
    window.localStorage.setItem(key, value);
  } catch {
    // Private window or blocked storage: the setting just isn't remembered.
  }
}

function clampRail(w: number): number {
  return Math.min(RAIL_MAX, Math.max(RAIL_MIN, Math.round(w)));
}

function initialRailWidth(): number {
  const n = Number(readStored(RAIL_WIDTH_KEY));
  return Number.isFinite(n) && n > 0 ? clampRail(n) : RAIL_DEFAULT;
}

// Two lines of the description in the rail; the full text is in the header.
const CLAMP_2 = {
  display: '-webkit-box',
  WebkitLineClamp: 2,
  WebkitBoxOrient: 'vertical',
  overflow: 'hidden',
} as const;

function RailResizer({ width, onResize }: { width: number; onResize: (w: number, persist: boolean) => void }) {
  const start = useRef<{ x: number; w: number } | null>(null);
  return (
    <Box
      role="separator"
      aria-orientation="vertical"
      aria-label="Resize fixer list"
      aria-valuemin={RAIL_MIN}
      aria-valuemax={RAIL_MAX}
      aria-valuenow={width}
      tabIndex={0}
      data-testid="repairs-rail-resizer"
      onPointerDown={(e) => {
        e.preventDefault();
        e.currentTarget.setPointerCapture(e.pointerId);
        start.current = { x: e.clientX, w: width };
      }}
      onPointerMove={(e) => {
        if (!start.current) return;
        onResize(start.current.w + e.clientX - start.current.x, false);
      }}
      onPointerUp={(e) => {
        if (!start.current) return;
        onResize(start.current.w + e.clientX - start.current.x, true);
        start.current = null;
      }}
      onDoubleClick={() => onResize(RAIL_DEFAULT, true)}
      onKeyDown={(e) => {
        if (e.key === 'ArrowLeft') onResize(width - RAIL_KEY_STEP, true);
        else if (e.key === 'ArrowRight') onResize(width + RAIL_KEY_STEP, true);
        else return;
        e.preventDefault();
      }}
      sx={{
        display: { xs: 'none', md: 'block' },
        width: 6,
        flexShrink: 0,
        cursor: 'col-resize',
        touchAction: 'none',
        borderRight: 1,
        borderColor: 'divider',
        '&:hover, &:focus-visible': { bgcolor: 'primary.main', opacity: 0.5, outline: 'none' },
      }}
    />
  );
}

/** "Preview only" (the fixer has no Apply) and "API only" (its trial cannot be started here). */
function FixerBadges({ fixer }: { fixer: RepairFixer }) {
  if (!fixer.plan_only && !fixer.api_only_reason) return null;
  return (
    <>
      {fixer.plan_only && (
        <Chip
          size="small"
          variant="outlined"
          label="Preview only"
          data-testid={`repairs-badge-preview-${fixer.id}`}
        />
      )}
      {fixer.api_only_reason && (
        <Chip
          size="small"
          variant="outlined"
          color="warning"
          label="API only"
          data-testid={`repairs-badge-api-only-${fixer.id}`}
        />
      )}
    </>
  );
}

type TrialButtonProps = Omit<ButtonProps, 'onClick' | 'disabled' | 'children'> & {
  fixer: RepairFixer;
  /** Disables the button (a trial is already running). */
  disabled?: boolean;
  onRun: (e: MouseEvent<HTMLButtonElement>) => void;
  children: ReactNode;
};

/**
 * Every control that starts a fixer's trial. For an API-only fixer it is
 * disabled and says why in a tooltip: a trial started without the params the
 * API takes can only fail. A disabled button fires no pointer events, so the
 * tooltip hangs on a focusable wrapper.
 */
function TrialButton({ fixer, disabled, onRun, children, ...rest }: TrialButtonProps) {
  const reason = fixer.api_only_reason;
  if (reason) {
    return (
      <Tooltip title={reason}>
        <span tabIndex={0} style={{ display: 'inline-block' }} data-testid={`repairs-api-only-hint-${fixer.id}`}>
          <Button {...rest} disabled>
            {children}
          </Button>
        </span>
      </Tooltip>
    );
  }
  return (
    <Button {...rest} disabled={disabled} onClick={onRun}>
      {children}
    </Button>
  );
}

function FixerRail({ repairs, width }: RepairsPanelProps & { width: number }) {
  const { fixers, selectedFixerId, trials } = repairs;
  return (
    <Box
      data-testid="repairs-rail"
      sx={{
        width: { xs: '100%', md: width },
        flexShrink: 0,
        borderBottom: { xs: 1, md: 0 },
        borderColor: 'divider',
        overflowY: 'auto',
      }}
    >
      <Stack direction="row" sx={{ alignItems: 'center', px: 2, pt: 1 }}>
        <Typography variant="overline" sx={{ flexGrow: 1 }}>
          Fixers
        </Typography>
        <Button
          size="small"
          startIcon={<RefreshIcon fontSize="small" />}
          onClick={repairs.reloadFixers}
          aria-label="Reload fixers"
        >
          Reload
        </Button>
      </Stack>
      {repairs.fixersLoading && <LinearProgress data-testid="repairs-fixers-loading" />}
      {repairs.fixersError && (
        <Alert
          severity="error"
          sx={{ m: 1 }}
          data-testid="repairs-fixers-error"
          action={
            <Button color="inherit" size="small" onClick={repairs.reloadFixers}>
              Retry
            </Button>
          }
        >
          {repairs.fixersError}
        </Alert>
      )}
      {!repairs.fixersLoading && !repairs.fixersError && fixers.length === 0 && (
        <Typography variant="body2" sx={{ p: 2, color: 'text.secondary' }} data-testid="repairs-no-fixers">
          No repair fixers are registered on this server.
        </Typography>
      )}
      {repairs.unlistedFixerId && (
        <Alert severity="info" sx={{ m: 1 }} data-testid="repairs-fixer-unlisted">
          <code>{repairs.unlistedFixerId}</code>{' '}
          {RETIRED_REPAIR_FIXER_IDS.has(repairs.unlistedFixerId)
            ? '(retired) is no longer in the lane. Its past runs stay in the history.'
            : '(not available) is not a fixer this server lists.'}
        </Alert>
      )}
      <List dense disablePadding>
        {fixers.map((f: RepairFixer, i) => {
          const trial = trials[f.id];
          const running = trial?.phase === 'running';
          const apply = applySummary(f.last_apply);
          // The server's order is the display order: a header wherever the
          // group changes, no client-side sort.
          const header = f.group && f.group !== fixers[i - 1]?.group;
          return (
            <Fragment key={f.id}>
              {header && (
                <ListSubheader
                  component="div"
                  data-testid={`repairs-group-${f.group}`}
                  sx={{ lineHeight: '32px', fontWeight: 600, borderBottom: 1, borderColor: 'divider' }}
                >
                  {f.group_title || f.group}
                </ListSubheader>
              )}
              <ListItemButton
                selected={f.id === selectedFixerId}
                onClick={() => repairs.selectFixer(f.id)}
                data-testid={`repairs-fixer-${f.id}`}
                sx={{ display: 'block', py: 1, borderBottom: 1, borderColor: 'divider' }}
              >
                <Stack direction="row" useFlexGap sx={{ alignItems: 'center', gap: 0.5, flexWrap: 'wrap' }}>
                  <Typography variant="subtitle2">{f.title}</Typography>
                  <FixerBadges fixer={f} />
                </Stack>
                <Typography
                  variant="body2"
                  title={f.description}
                  data-testid={`repairs-fixer-summary-${f.id}`}
                  sx={{ color: 'text.secondary', mb: 0.5, ...CLAMP_2 }}
                >
                  {f.summary || f.description}
                </Typography>
                <Typography variant="caption" component="div" data-testid={`repairs-fixer-plan-${f.id}`}>
                  {f.permitted === false ? "Needs access you don't have" : planSummary(f.last_plan, trial)}
                </Typography>
                {apply && (
                  <Typography variant="caption" component="div" sx={{ color: 'text.secondary' }}>
                    {apply}
                  </Typography>
                )}
                {f.permitted !== false && (
                  <TrialButton
                    fixer={f}
                    size="small"
                    variant="outlined"
                    sx={{ mt: 0.5 }}
                    disabled={running}
                    data-testid={`repairs-run-trial-${f.id}`}
                    onRun={(e) => {
                      // The row is also a button (select); run the trial without
                      // re-selecting through the bubbling click.
                      e.stopPropagation();
                      repairs.selectFixer(f.id);
                      repairs.dispatch({ lane: 'repairs', type: 'runTrial', fixerId: f.id });
                    }}
                  >
                    {running ? 'Trial running…' : 'Run trial'}
                  </TrialButton>
                )}
              </ListItemButton>
            </Fragment>
          );
        })}
      </List>
    </Box>
  );
}

/**
 * One chip per row class on the current tab, each with the count of rows it
 * lists. Clicking a chip narrows the rows to that class ("All" clears it), so
 * every count here opens exactly the rows, and through them the books, it
 * counts.
 */
function ClassChips({ repairs }: RepairsPanelProps) {
  const counts = repairs.page?.by_class_in_filter;
  if (!counts || Object.keys(counts).length === 0) {
    // Keep a stale class filter clearable even when the tab has no classes.
    if (!repairs.rowClass) return null;
  }
  const entries = Object.entries(counts ?? {}).sort(([a], [b]) => a.localeCompare(b));
  const total = entries.reduce((n, [, v]) => n + v, 0);
  return (
    <Stack
      direction="row"
      spacing={1}
      useFlexGap
      sx={{ px: 2, py: 1, flexWrap: 'wrap', alignItems: 'center' }}
      data-testid="repairs-class-chips"
    >
      <Chip
        size="small"
        label={`All (${total})`}
        color={repairs.rowClass === null ? 'primary' : 'default'}
        variant={repairs.rowClass === null ? 'filled' : 'outlined'}
        onClick={() => repairs.setRowClass(null)}
        data-testid="repairs-class-all"
      />
      {entries.map(([c, n]) => (
        <Chip
          key={c}
          size="small"
          label={`${classLabel(c)} (${n})`}
          color={repairs.rowClass === c ? 'primary' : 'default'}
          variant={repairs.rowClass === c ? 'filled' : 'outlined'}
          onClick={() => repairs.setRowClass(repairs.rowClass === c ? null : c)}
          data-testid={`repairs-class-${c}`}
        />
      ))}
    </Stack>
  );
}


/** Words for the skip kinds fixers report; an unknown kind shows as is. */
export const SKIP_KIND_LABEL: Record<string, string> = {
  cannot_be_added: 'The missing files cannot be added',
  skipped_fragment: 'Chapter file — use "Merge chapter files into their book"',
  skipped_possible_fragment: 'Possible fragment (not proven)',
  skipped_needs_manual: 'Needs manual',
  skipped_user_locked: 'User-locked title or author',
  skipped_repair_locked: 'Locked by an earlier repair',
  skipped_provider_title: 'Title from a metadata provider',
  skipped_owner_manual: 'Doctor Who / Big Finish / Torchwood (manual)',
  skipped_guard_unreadable: 'Could not read for the guard',
  skipped_co_owner: 'Another book owns the same file',
  skipped_co_owner_duplicate_copy: 'A second copy of the parent owns the same file (deduplicate first)',
  skipped_existing_book: 'A book of this title exists (durations differ)',
  skipped_retagged_copies: "Re-tagged copies of an existing book's chapters",
  skipped_lone_chapter: 'Fewer than three chapters share its name',
  skipped_scattered_numbered: 'Numbered file left over in a folder of several works',
  skipped_no_chapter_key: 'Chapter title but no chapter number in the file name',
  skipped_unplaced: 'Taken into no chapter group',
  skipped_cleared_by_field_lock: 'Series cleared or overridden (field lock)',
  skipped_cleared_by_manual: 'Series cleared by a user edit',
  skipped_cleared_by_batch: 'Series cleared by a batch edit',
  skipped_cleared_by_undo: 'Series cleared by undo last apply',
  skipped_cleared_by_operation_revert: 'Series cleared by an operation revert',
  skipped_cleared_by_fixer: 'Series cleared by a maintenance fixer',
  skipped_cleared_by_metadata_apply: 'Series cleared by a metadata apply',
  skipped_cleared_by_other: 'Series cleared (other source)',
  skipped_not_stale: 'Series id is set again',
  skipped_gone: 'Book no longer exists',
  skipped_series_mismatch: 'Series evidence disagrees',
  skipped_history_unreadable: 'Could not read series history',
  skipped_no_provider_author: 'No provider author on record',
  skipped_multi_author: 'Several authors — needs a person',
  skipped_implausible_author: 'Provider author is not a plausible name',
  skipped_ambiguous_author: 'Several existing authors match the name',
  skipped_swapped_title_author: 'Title and author swapped — use "Fix swapped title and author"',
  skipped_not_swapped: 'No longer swapped',
  skipped_relink_series_first: 'Stale series object on the book row — choose its series by hand first',
  skipped_split_refused: 'Splitter will not split the name',
  skipped_implausible_part: 'A part looks like a title or junk',
  skipped_contributor_role: 'Names contributor roles (translator, editor)',
  skipped_part_is_narrator: 'One of the names is the narrator, and nothing proves they wrote it',
  skipped_doubled_author: 'Same author repeated',
  skipped_anthology: 'Too many names (anthology or cast)',
  skipped_names_a_title: 'The name is a book or series title',
  skipped_not_combined: 'No longer a combined credit',
  skipped_same_audio_other_row: 'Same chapters in another row of the folder',
  skipped_ambiguous: 'Matches more than one parent',
  skipped_copy_unproven: 'Copy not proven (no import path or hash)',
  skipped_no_hash: 'Copy not proven (a file hash is missing)',
  held_ambiguous_parent: 'Hash matches more than one multi-file book',
  held_whole_book: 'Long enough to be a whole book, not a chapter',
  held_author_folder: "The parent is an author's folder, not a book",
  held_file_absent: 'A file is not on disk (kept, may be the only copy)',
  held_degenerate_hash: 'Hash proves nothing (empty file, or sizes differ)',
  held_short_or_boilerplate: 'Short or boilerplate file (shared by different works)',
  held_partial_hash_unproven: 'Over 100 MB: whole-file comparison could not run',
  held_partial_hash_mismatch: 'Over 100 MB: whole files differ despite equal sampled hashes',
  skipped_moved_unproven: 'Move not proven (name and size only)',
  skipped_duration_gate: 'Files too long to be chapters',
  skipped_duration_unknown: 'Chapter durations unknown',
  skipped_no_files: 'A book has no file rows',
  held_duration_gate: 'Held: files too long to be chapters',
  held_duration_unknown: 'Held: chapter durations unknown',
  held_distinct_works: 'Held: looks like several books, not chapters',
  skipped_files_missing: 'Files missing on disk',
  skipped_unreadable: 'Could not read a file',
  skipped_track_order: 'Chapter order cannot be told',
  skipped_no_survivor: 'No book can keep the chapters',
  skipped_stranded: 'Emptied by an unfinished repair',
  skipped_numbered_set_unsure: 'Numbered files may be several works',
  skipped_fill_conflict: 'The chapters disagree on a narrator, ASIN, series or co-author list: pick one by hand',
  skipped_what_if: 'What-if plan (never applied)',
  skipped_interrupted_run: 'An earlier repair of this folder did not finish',
  // maintenance.merge-cleanup (a preview: nothing here has an Apply control).
  runtime_incomplete: 'A book has a file with no measured length, so its runtime cannot be compared',
  size_incomplete: 'A book has a file with no recorded size, so the same-audio check cannot be made',
  runtime_includes_missing: 'The answer changes if the chapters that are off disk are counted',
  placeholder_metadata: 'A title or author is a placeholder (Unknown), so it says nothing about the book',
  dangling_author: 'A credit points at an author that no longer exists',
  title_author_swapped: 'One book has its title and author swapped; "Fix swapped title and author" repairs it',
  repoint_target_not_same_work: 'The book it would be repointed at does not look like the same work',
  sync_redirect_broken: 'An Audiobookshelf sync redirect is broken and cannot be followed',
  runtime_ambiguous: 'Lengths do not settle it (about half as long, or a very short file)',
  suspicious: 'Looks like a wrong merge, but only one sign says so',
  cannot_tell: 'Cannot tell whether the two are the same work',
  merge_looks_correct: 'The merge looks right (same work, similar length)',
  no_longer_merged: 'No longer merged into another book',
  gone: 'No longer a live merged book with files',
  chain_over_cap: 'Merge chain is longer than 10 books',
  cycle_not_head: 'Part of a merge loop; another book in the loop is handled first',
  repoint_ambiguous: 'Merge target is gone and more than one live book could replace it',
  repoint_group_no_primary: 'Merge target is gone and its group has live books but no main version to point at',
  dead_end_shared: 'Other live copies of this book lead to a missing book too; none is chosen to keep',
  handled_by_version_group_repair: 'Handled by "Pick the main version of each book"',
  retired_shell: 'Holds file rows retired from another book',
  cross_group: 'The two books are in different version groups',
  swap_target_not_primary: "The merge target is not its version group's main version",
  swap_would_not_crown_keeper: "Swapping would not make the longer book its group's main version",
  group_needs_handoff: 'Its version group would be left with no main version',
  sync_redirect_present: 'An Audiobookshelf sync redirect points away from this book',
  owner_says_distinct: 'You rejected joining these two books',
  owner_veto_unresolvable: 'A reject of yours could not be matched to one book',
  // reconcile.missing-files: why a book the scan found missing is left alone.
  no_candidate: 'No candidate file found',
  book_gone: 'The book is gone or retired since the scan',
  path_changed: "The book's path is no longer the one the scan found missing",
  not_missing: 'The file is on disk again',
  file_gone: 'The matched file is no longer on disk',
  file_tracked: 'The matched file now belongs to another book',
  no_file_row: 'No single file record to repoint (none, or more than one)',
  own_row_at_match: 'The book already has a file record at the matched file',
  shared_match: 'The scan matched the file to more than one book',
  index_warming: 'File index still warming up (try again shortly)',
  error: 'Error',
};

/**
 * One chip per row flag with its count. A flag rides alongside a row's class
 * and skip kind, so its count spans both tabs; clicking the chip pages exactly
 * the rows it counts (filter `flag:<name>`; "every count opens its books"),
 * and clicking it again goes back to the applicable rows. The count is the
 * whole plan's, so the full set of chips is offered only when no class
 * narrows the list. A class selected AFTER a flag leaves the flag filter
 * applied (the list is that flag's rows of the class), so the active flag's
 * chip stays, without a count that would not be what the list shows, and
 * clicking it clears the flag while keeping the class.
 */
function FlagChips({ repairs }: RepairsPanelProps) {
  const counts = repairs.page?.by_flag;
  const flags = Object.keys(counts ?? {}).sort((a, b) => a.localeCompare(b));
  const shown = repairs.rowClass ? flags.filter((f) => repairs.filter === flagFilter(f)) : flags;
  if (!counts || shown.length === 0) return null;
  return (
    <Stack
      direction="row"
      spacing={1}
      useFlexGap
      sx={{ px: 2, py: 1, flexWrap: 'wrap', alignItems: 'center' }}
      data-testid="repairs-flag-chips"
    >
      {shown.map((f) => {
        const active = repairs.filter === flagFilter(f);
        return (
          <Chip
            key={f}
            size="small"
            clickable
            label={repairs.rowClass ? flagLabel(f) : `${flagLabel(f)} (${counts[f]})`}
            color={active ? 'primary' : 'default'}
            variant={active ? 'filled' : 'outlined'}
            onClick={() => repairs.setFilter(active ? 'applicable' : flagFilter(f))}
            data-testid={`repairs-flag-${f}`}
          />
        );
      })}
    </Stack>
  );
}

/**
 * One chip per skip kind with its count. Each chip pages exactly the rows it
 * counts ("every count opens its books"); "All skipped" goes back. Under a
 * selected row class the counts are that class's (skipped_by_kind_in_class),
 * since a kind chip then pages only the class's rows.
 */
function SkipKindChips({ repairs }: RepairsPanelProps) {
  const counts =
    (repairs.rowClass ? repairs.page?.skipped_by_kind_in_class : repairs.page?.skipped_by_kind) ?? {};
  // Older servers still count protected rows. Keep them accessible under All skipped.
  const total = sumCounts(counts);
  if (!total) return null;
  const kinds = Object.keys(counts)
    .filter((kind) => kind !== 'skipped_itunes')
    .sort((a, b) => counts[b] - counts[a] || a.localeCompare(b));
  return (
    <Stack
      direction="row"
      spacing={1}
      useFlexGap
      sx={{ px: 2, py: 1, flexWrap: 'wrap' }}
      data-testid="repairs-skip-kinds"
    >
      <Chip
        size="small"
        clickable
        label={`All skipped (${total})`}
        color={repairs.filter === 'skipped' ? 'primary' : 'default'}
        variant={repairs.filter === 'skipped' ? 'filled' : 'outlined'}
        onClick={() => repairs.setFilter('skipped')}
        data-testid="repairs-skip-kind-all"
      />
      {/* The owner's rows: the whole plan's count, so offered only when no
          class narrows the list (the count must be what the chip opens). */}
      {!repairs.rowClass && (repairs.page?.owner_applicable ?? 0) > 0 && (
        <Chip
          size="small"
          clickable
          label={`Owner apply (${repairs.page?.owner_applicable})`}
          color={repairs.filter === 'owner_applicable' ? 'secondary' : 'default'}
          variant={repairs.filter === 'owner_applicable' ? 'filled' : 'outlined'}
          onClick={() => repairs.setFilter('owner_applicable')}
          data-testid="repairs-skip-kind-owner"
        />
      )}
      {kinds.map((k) => {
        const active = repairs.filter === `skipped:${k}`;
        return (
          <Chip
            key={k}
            size="small"
            clickable
            label={`${SKIP_KIND_LABEL[k] ?? k} (${counts[k]})`}
            color={active ? 'primary' : 'default'}
            variant={active ? 'filled' : 'outlined'}
            onClick={() => repairs.setFilter(`skipped:${k}`)}
            data-testid={`repairs-skip-kind-${k}`}
          />
        );
      })}
    </Stack>
  );
}

function FixerHeader({ fixer }: { fixer: RepairFixer }) {
  const { title, description } = fixer;
  const [open, setOpen] = useState(() => readStored(DESC_OPEN_KEY) === '1');
  const toggle = () => {
    setOpen((o) => {
      writeStored(DESC_OPEN_KEY, o ? '0' : '1');
      return !o;
    });
  };
  return (
    <Box sx={{ px: 2, py: 1, borderBottom: 1, borderColor: 'divider' }} data-testid="repairs-fixer-header">
      <Stack direction="row" sx={{ alignItems: 'baseline', gap: 1 }}>
        <Typography variant="h6" sx={{ flexShrink: 0 }}>
          {title}
        </Typography>
        <FixerBadges fixer={fixer} />
        <Typography
          variant="body2"
          data-testid="repairs-fixer-description"
          sx={{
            color: 'text.secondary',
            flex: 1,
            minWidth: 0,
            ...(open ? {} : { whiteSpace: 'nowrap', overflow: 'hidden', textOverflow: 'ellipsis' }),
          }}
        >
          {description}
        </Typography>
        <Button size="small" onClick={toggle} aria-expanded={open} data-testid="repairs-description-toggle" sx={{ flexShrink: 0 }}>
          {open ? 'Less' : 'More'}
        </Button>
      </Stack>
      {open && (
        <Typography variant="caption" component="div" sx={{ color: 'text.secondary', mt: 0.5 }}>
          A trial writes nothing. Applying writes the chosen rows and records each change in the
          book history. If a library scan is running, it pauses briefly while the rows are written.
        </Typography>
      )}
    </Box>
  );
}

function RowsView({ repairs, viewMode = 'compact' }: RepairsPanelProps) {
  if (viewMode === 'two-column') return <RepairsDetailsView repairs={repairs} />;
  if (viewMode === 'candidates') return <RepairsGroupedView repairs={repairs} />;
  return <RepairsCompactView repairs={repairs} />;
}

function PlanView({ repairs, viewMode }: RepairsPanelProps) {
  const fixer = repairs.selectedFixer;
  const { page, planOpId, trial } = repairs;
  if (!fixer) return null;

  const runTrial = () => repairs.dispatch({ lane: 'repairs', type: 'runTrial', fixerId: fixer.id });
  const running = trial?.phase === 'running';
  // Under a selected class the tabs list only that class's rows, so their
  // labels count only them ("every count opens its books"). The page's own
  // class decides, so a label never counts rows of a class the list is not
  // (yet) showing.
  const inClass = !!page?.class;
  const skippedTotal = sumCounts(
    inClass && page?.skipped_by_kind_in_class ? page.skipped_by_kind_in_class : page?.skipped_by_kind
  );
  const selectedCount = repairs.selectedRowIds.size;
  const applicable = (inClass ? page?.applicable_in_class : undefined) ?? page?.applicable ?? 0;
  const remaining = repairs.remainingApplicable ?? 0;
  // Only a trial the reviewer started holds Apply off; the refresh after an apply
  // does not (trialBlocksApply).
  const applyDisabled = repairs.applying || repairs.applyPreparing || trialBlocksApply(trial);

  // The server marks a fixer the caller may not use and leaves its last runs
  // off; every control below would be refused, so none is offered.
  if (fixer.permitted === false) {
    return (
      <Box sx={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column', minHeight: 0 }}>
        <FixerHeader fixer={fixer} />
        <Alert severity="warning" sx={{ m: 2 }} data-testid="repairs-fixer-forbidden">
          You don't have permission to use this repair. Its trial rows can include other people's
          data, so they are shown only to accounts with the access it needs. Ask an administrator
          if you need it.
        </Alert>
      </Box>
    );
  }

  return (
    <Box sx={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column', minHeight: 0 }}>
      <FixerHeader fixer={fixer} />

      {running && (
        <Alert severity="info" sx={{ m: 2, mb: 0 }} data-testid="repairs-trial-running" icon={<CircularProgress size={18} />}>
          {trial?.afterApply ? (
            <>
              Refreshing the trial after your apply. The rows below are from before it; the rows it
              wrote leave the list when the new trial finishes. You can keep applying rows meanwhile;
              a row it already wrote is left alone.
            </>
          ) : (
            <>
              Trial running. Rows appear here when it finishes
              {planOpId ? '; the rows below are from the previous trial.' : '.'}
            </>
          )}
        </Alert>
      )}
      {trial?.phase === 'failed' && (
        <Alert
          severity="error"
          sx={{ m: 2, mb: 0 }}
          data-testid="repairs-trial-failed"
          action={
            <TrialButton fixer={fixer} color="inherit" size="small" onRun={runTrial}>
              Run trial again
            </TrialButton>
          }
        >
          {trial.message}
        </Alert>
      )}
      {!trial &&
        fixer.last_plan &&
        fixer.last_plan.status !== 'completed' &&
        fixer.last_plan.status !== 'queued' &&
        fixer.last_plan.status !== 'running' && (
        <Alert severity="error" sx={{ m: 2, mb: 0 }} data-testid="repairs-last-trial-failed">
          The last trial ended {fixer.last_plan.status}
          {fixer.last_plan.error ? `: ${fixer.last_plan.error}` : '.'}
        </Alert>
      )}

      {!planOpId && !running && (
        <Box sx={{ p: 3 }} data-testid="repairs-no-trial">
          <Typography variant="body2" sx={{ mb: 1 }}>
            {fixer.api_only_reason
              ? `No completed trial for this fixer yet. ${fixer.api_only_reason}`
              : 'No completed trial for this fixer yet. Run one to see what it would change.'}
          </Typography>
          <TrialButton fixer={fixer} variant="contained" onRun={runTrial}>
            Run trial
          </TrialButton>
        </Box>
      )}

      {planOpId && (
        <>
          <Stack
            direction="row"
            spacing={1}
            useFlexGap
            sx={{ px: 2, pt: 1, flexWrap: 'wrap', alignItems: 'center' }}
          >
            <Tabs
              value={
                isFlagFilter(repairs.filter) ? false : isSkippedFilter(repairs.filter) ? 'skipped' : 'applicable'
              }
              onChange={(_, v: 'applicable' | 'skipped') => repairs.setFilter(v)}
              aria-label="Trial rows"
              sx={{ minHeight: 40 }}
            >
              <Tab
                value="applicable"
                label={page ? `Applicable (${applicable})` : 'Applicable'}
                data-testid="repairs-tab-applicable"
              />
              <Tab
                value="skipped"
                label={page ? `Skipped (${skippedTotal})` : 'Skipped'}
                data-testid="repairs-tab-skipped"
              />
            </Tabs>
            {page && (
              <Chip size="small" variant="outlined" label={`Trial ${ageOf(page.planned_at)}`} />
            )}
            <Box sx={{ flexGrow: 1 }} />
            <Button size="small" onClick={runTrial} disabled={running} data-testid="repairs-rerun-trial">
              Re-run trial
            </Button>
          </Stack>
          <ClassChips repairs={repairs} />
          <FlagChips repairs={repairs} />

          {repairs.filter === 'applicable' && fixer.plan_only && (
            <Alert severity="info" sx={{ mx: 2, my: 1 }} data-testid="repairs-plan-only">
              Preview only: this repair has no Apply yet. The rows show what it would do; nothing is written.
            </Alert>
          )}

          {repairs.filter === 'applicable' && !fixer.plan_only && (
            <Stack
              direction="row"
              spacing={1}
              useFlexGap
              sx={{ px: 2, py: 1, flexWrap: 'wrap', alignItems: 'center' }}
            >
              <Button size="small" onClick={repairs.selectPage} disabled={repairs.rows.length === 0}>
                Select page
              </Button>
              <Button size="small" onClick={repairs.clearSelection} disabled={selectedCount === 0}>
                Clear
              </Button>
              <Typography variant="body2" data-testid="repairs-selected-count">
                {selectedCount} selected
              </Typography>
              <Box sx={{ flexGrow: 1 }} />
              <Button
                size="small"
                variant="contained"
                disabled={applyDisabled || selectedCount === 0}
                data-testid="repairs-apply-selected"
                onClick={() =>
                  repairs.dispatch({
                    lane: 'repairs',
                    type: 'applyRows',
                    fixerId: fixer.id,
                    planOpId,
                    rowIds: [...repairs.selectedRowIds],
                  })
                }
              >
                Apply selected ({selectedCount})
              </Button>
              <Button
                size="small"
                variant="outlined"
                color="warning"
                disabled={applyDisabled || !page || remaining === 0}
                data-testid="repairs-apply-all"
                onClick={() =>
                  repairs.dispatch({
                    lane: 'repairs',
                    type: 'applyAllApplicable',
                    fixerId: fixer.id,
                    planOpId,
                    rowClass: repairs.rowClass ?? undefined,
                  })
                }
              >
                {repairs.rowClass
                  ? `Apply all applicable in this class (${remaining})`
                  : `Apply all applicable (${remaining})`}
              </Button>
            </Stack>
          )}

          {isSkippedFilter(repairs.filter) && <SkipKindChips repairs={repairs} />}

          {repairs.applying && (
            <Alert severity="info" sx={{ mx: 2 }} data-testid="repairs-applying" icon={<CircularProgress size={18} />}>
              Applying… If a library scan is running it pauses briefly while the rows are written.
            </Alert>
          )}
          {repairs.applyError && (
            <Alert
              severity={repairs.applyError.severity}
              sx={{ mx: 2 }}
              data-testid="repairs-apply-error"
            >
              {repairs.applyError.message}
            </Alert>
          )}
          {repairs.applyResult && (
            <Alert
              severity={applySeverity(repairs.applyResult)}
              sx={{ mx: 2 }}
              data-testid="repairs-apply-result"
              action={
                <>
                  <TrialButton fixer={fixer} color="inherit" size="small" onRun={runTrial} disabled={running}>
                    Re-run trial
                  </TrialButton>
                  <Button
                    color="inherit"
                    size="small"
                    onClick={repairs.dismissApplyResult}
                    data-testid="repairs-apply-result-dismiss"
                  >
                    Dismiss
                  </Button>
                </>
              }
            >
              <AlertTitle>{repairs.applyResult.dry_run ? 'Preview' : 'Apply finished'}</AlertTitle>
              {summarizeApply(repairs.applyResult)}
              {repairs.applyResult.changed_since_plan > 0 &&
                '. Rows that changed since the trial were left alone; re-run the trial to pick them up.'}
              {repairs.applyResult.replan_error &&
                `. The trial could not be refreshed automatically (${repairs.applyResult.replan_error}); re-run it to drop the applied rows.`}
              {(repairs.applyResult.retry_later ?? 0) > 0 &&
                '. Rows marked "Retry later" could not be checked right now; apply them again in a few minutes.'}
              {(repairs.applyResult.by_outcome.canceled_skipped ?? 0) > 0 &&
                '. The apply was canceled; rows marked "Canceled" were not applied, or were stopped partway. Apply them again to finish them.'}
              {!repairs.applyResult.dry_run && repairs.appliedRows.length > 0 && (
                <Typography variant="body2" sx={{ mt: 0.5 }} data-testid="repairs-apply-result-rows">
                  {summarizeAppliedRows(repairs.appliedRows)}
                </Typography>
              )}
            </Alert>
          )}

          {repairs.rowsLoading && <LinearProgress data-testid="repairs-rows-loading" />}
          <Box sx={{ flex: 1, minHeight: 0, overflow: 'auto' }}>
            {repairs.rowsError && repairs.rowsForbidden && (
              <Alert severity="warning" sx={{ m: 2 }} data-testid="repairs-rows-forbidden">
                You don't have permission to view this repair's trial rows ({repairs.rowsError}). They
                can include other people's data, so they are shown only to accounts with the access
                this repair needs.
              </Alert>
            )}
            {repairs.rowsError && !repairs.rowsForbidden && (
              <Alert
                severity={repairs.rowsNeedRerun ? 'warning' : 'error'}
                sx={{ m: 2 }}
                data-testid="repairs-rows-error"
                action={
                  repairs.rowsNeedRerun ? (
                    <TrialButton
                      fixer={fixer}
                      color="inherit"
                      size="small"
                      onRun={runTrial}
                      disabled={running}
                      data-testid="repairs-rows-rerun"
                    >
                      Run plan again
                    </TrialButton>
                  ) : (
                    <Button color="inherit" size="small" onClick={repairs.reloadRows}>
                      Retry
                    </Button>
                  )
                }
              >
                {repairs.rowsError}
              </Alert>
            )}
            {page && page.total === 0 && (
              <Typography variant="body2" sx={{ p: 3, color: 'text.secondary' }} data-testid="repairs-rows-empty">
                {repairs.filter === 'applicable'
                  ? 'This trial found nothing to repair.'
                  : 'The trial skipped no rows.'}
              </Typography>
            )}
            {page && page.total > 0 && <RowsView repairs={repairs} viewMode={viewMode} />}
          </Box>
          {page && page.total > 0 && (
            <TablePagination
              component="div"
              count={page.total}
              page={Math.floor(repairs.offset / repairs.pageSize)}
              rowsPerPage={repairs.pageSize}
              rowsPerPageOptions={[...REPAIRS_PAGE_SIZES]}
              onPageChange={(_, p) => repairs.setOffset(p * repairs.pageSize)}
              onRowsPerPageChange={(e) => repairs.setPageSize(Number(e.target.value))}
            />
          )}
        </>
      )}
    </Box>
  );
}

export function RepairsPanel({ repairs, viewMode = 'compact' }: RepairsPanelProps) {
  const formFixer = repairs.fixers.find((f) => f.id === repairs.inputFormFixerId);
  const [railWidth, setRailWidth] = useState(initialRailWidth);
  const resizeRail = useCallback((w: number, persist: boolean) => {
    const next = clampRail(w);
    setRailWidth(next);
    if (persist) writeStored(RAIL_WIDTH_KEY, String(next));
  }, []);
  return (
    <Box
      data-testid="repairs-panel"
      sx={{
        flex: 1,
        minHeight: 0,
        display: 'flex',
        flexDirection: { xs: 'column', md: 'row' },
      }}
    >
      <FixerRail repairs={repairs} width={railWidth} />
      <RailResizer width={railWidth} onResize={resizeRail} />
      {repairs.selectedFixer ? (
        <PlanView repairs={repairs} viewMode={viewMode} />
      ) : (
        !repairs.fixersLoading &&
        !repairs.fixersError &&
        repairs.fixers.length > 0 && (
          <Typography variant="body2" sx={{ p: 3, color: 'text.secondary' }}>
            Pick a fixer on the left.
          </Typography>
        )
      )}
      {formFixer?.input_form === 'audible_export' && (
        <AudibleExportDialog
          onClose={repairs.closeInputForm}
          onStart={(params) =>
            repairs.dispatch({ lane: 'repairs', type: 'runTrial', fixerId: formFixer.id, params })
          }
        />
      )}
    </Box>
  );
}
