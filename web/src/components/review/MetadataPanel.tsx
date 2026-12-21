// file: web/src/components/review/MetadataPanel.tsx
// guid: 3f9a2c07-5b41-4e86-9d02-7c1e8b503a64
//
// The metadata lane's full surface: queue rail, comparison spine, action bar.
//
// This is the symmetry DupesPanel left owing. Both other lanes were extracted
// when they were ported, so the shell's lane branch was one line for regroup,
// one line for dupes, and sixty for metadata -- the oldest lane was the only
// one still assembled inside the shell. Lifting it means ReviewWorkspace owns
// lane selection and cross-lane chrome, and each lane owns its own layout.
//
// The stale-refetch CONFIRMATION stays in the shell. Refetching every stale row
// is thousands of external provider calls, and the dialog that guards it is
// cross-lane chrome sitting alongside the rescore dialog; this panel raises the
// intent and the shell decides how to ask. A single-row refetch needs no dialog
// and is handled here.

import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Chip,
  Dialog,
  DialogContent,
  DialogTitle,
  LinearProgress,
  Stack,
  Typography,
} from '@mui/material';

import * as api from '../../services/api';
import type { Book, MetadataCandidate } from '../../services/api';
import { MetadataSearchDialog } from '../audiobooks/MetadataSearchDialog';
import type { CandidatesContext } from './spine/CandidatesCard';
import {
  CANDIDATE_APPLY_CONCURRENCY,
  CandidateLoader,
  applyCandidateToBook,
  createLimiter,
} from './spine/candidateLoader';
import { QueueRail } from './QueueRail';
import { CompareSpine, type SpineViewMode } from './spine/CompareSpine';
import { SeriesSearchDialog } from './SeriesSearchDialog';
import { ActionBar } from './ActionBar';
import { SelectionBar } from './SelectionBar';
import { LANES } from './lanes';
import { METADATA_SHORTCUTS, useMetadataKeys } from './lanes/useMetadataKeys';
import { bookPath } from '../../lib/pagePaths';
import type { MetadataLane } from './lanes/useMetadataLane';

export interface MetadataPanelProps {
  metadata: MetadataLane;
  viewMode: SpineViewMode;
  /** Rows with no candidate at all; shown in the action bar's summary. */
  unmatchedCount: number;
  /**
   * Raised when the reviewer asks to refetch every stale row. Undefined when
   * nothing is stale, which is what hides the control -- the rail treats an
   * absent handler as "not offered" rather than rendering a dead button.
   */
  onRefetchStale?: () => void;
  /** Surface errors and confirmations; also handed to the search dialog. */
  toast: (
    message: string,
    severity?: 'success' | 'error' | 'warning' | 'info',
    action?: { label: string; onClick: () => void }
  ) => void;
}

/** How long MetadataPanel waits for more apply completions before reloading. */
const APPLIED_REFRESH_DEBOUNCE_MS = 1500;

export function MetadataPanel({
  metadata,
  viewMode,
  unmatchedCount,
  onRefetchStale,
  toast,
}: MetadataPanelProps) {
  const [seriesIds, setSeriesIds] = useState<string[] | null>(null);
  // The rail carries CandidateBookInfo, which is not the full Book the search
  // dialog edits, so opening the dialog needs a fetch. Held as the book itself
  // rather than an id so the dialog never renders against a half-loaded row.
  const [searchBook, setSearchBook] = useState<Book | null>(null);

  // Background applies finish one by one while the reviewer keeps working.
  // Each completion asks for a lane refresh, and a refresh reloads the rail;
  // coalesce completions that land close together into one reload so the
  // list is not yanked once per book.
  const refreshTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const { refresh } = metadata;
  const refreshSoon = useCallback(() => {
    if (refreshTimer.current) clearTimeout(refreshTimer.current);
    refreshTimer.current = setTimeout(() => {
      refreshTimer.current = null;
      refresh();
    }, APPLIED_REFRESH_DEBOUNCE_MS);
  }, [refresh]);
  useEffect(
    () => () => {
      if (refreshTimer.current) clearTimeout(refreshTimer.current);
    },
    []
  );

  // The candidates view. One loader for the panel (its cap of 4 searches in
  // flight is per page, not per card) and one apply limiter (4 background
  // applies at a time). Both live as long as the panel, so a book's answer is
  // still there when the reviewer scrolls back to it.
  const candidateLoader = useMemo(
    () =>
      new CandidateLoader(async (bookId, q, onPartial, searchOpts) => {
        if (!q.browse) {
          const resp = await api.searchMetadataForBook(
            bookId,
            q.title,
            q.author || undefined,
            undefined,
            undefined,
            undefined,
            searchOpts?.refresh
          );
          return resp.results ?? [];
        }
        // Search again: the local author catalog answers at once (no
        // provider request), then the full browse search replaces it. A
        // failed catalog read only loses the early answer.
        const opts = { browse: true };
        if (q.author.trim()) {
          void api
            .searchMetadataForBook(
              bookId,
              q.title,
              q.author,
              undefined,
              undefined,
              undefined,
              undefined,
              {
                ...opts,
                catalogOnly: true,
              }
            )
            .then((resp) => {
              if (resp.results?.length) onPartial?.(resp.results);
            })
            .catch(() => undefined);
        }
        const resp = await api.searchMetadataForBook(
          bookId,
          q.title,
          q.author || undefined,
          undefined,
          undefined,
          undefined,
          searchOpts?.refresh,
          opts
        );
        return resp.results ?? [];
      }),
    []
  );
  const applyLimiter = useMemo(() => createLimiter(CANDIDATE_APPLY_CONCURRENCY), []);
  // Read at click time, so the context below stays stable (it is a prop of
  // every memoized card) while the toggle still decides each apply.
  const applyModeRef = useRef(metadata.bulkApplyMode);
  useEffect(() => {
    applyModeRef.current = metadata.bulkApplyMode;
  }, [metadata.bulkApplyMode]);

  // One apply per book at a time: two queued applies of the same book refuse
  // each other (StagedPick), so a second click waits for the first to settle.
  const applyingBooks = useRef(new Set<string>());
  const applyCandidate = useCallback(
    async (bookId: string, candidate: MetadataCandidate): Promise<boolean> => {
      if (applyingBooks.current.has(bookId)) {
        toast('An apply for this book is already running; wait for it to finish.', 'warning');
        return false;
      }
      applyingBooks.current.add(bookId);
      try {
        return await applyLimiter(() =>
          applyCandidateToBook({
            bookId,
            candidate,
            mode: applyModeRef.current,
            toast,
            onApplied: refreshSoon,
          })
        );
      } finally {
        applyingBooks.current.delete(bookId);
      }
    },
    [applyLimiter, toast, refreshSoon]
  );
  const candidatesCtx: CandidatesContext = useMemo(
    () => ({ loader: candidateLoader, apply: applyCandidate }),
    [candidateLoader, applyCandidate]
  );

  const openSearch = useCallback(
    (bookId: string) => {
      void (async () => {
        try {
          setSearchBook(await api.getBook(bookId));
        } catch (err) {
          toast(err instanceof Error ? err.message : 'Could not load that book', 'error');
        }
      })();
    },
    [toast]
  );

  // Retry for one row goes through the same op as the bar's bulk retry, so a
  // no-match mark is cleared first (the fetch skips marked books). The row's
  // own button is the confirmation: one book needs no prompt.
  const { searchAgain } = metadata;
  const retrySearch = useCallback(
    (bookId: string) => void searchAgain([bookId], () => Promise.resolve(true)),
    [searchAgain]
  );
  const openBook = useCallback((bookId: string) => {
    // A new tab, so the review page keeps its place, filters and selection.
    window.open(bookPath(bookId), '_blank', 'noopener');
  }, []);
  const keys = useMetadataKeys({
    // Off while the search dialog is up; isKeyboardShortcutSuppressed covers
    // focus inside it, this covers the moment before focus lands.
    active: !searchBook,
    rows: metadata.rows,
    rowState: metadata.spineCtx.rowState,
    onAction: metadata.spineCtx.onAction,
    onToggleExpand: metadata.spineCtx.onToggleExpand,
    onToggleSelect: metadata.spineCtx.onToggleSelect,
    onManualSearch: openSearch,
    onRetrySearch: retrySearch,
    onOpenBook: openBook,
  });
  const { focusedId } = keys;
  const spineCtx = useMemo(
    () => ({
      ...metadata.spineCtx,
      onManualSearch: openSearch,
      onRetrySearch: retrySearch,
      focusedId,
    }),
    [metadata.spineCtx, openSearch, retrySearch, focusedId]
  );

  return (
    <>
      <Box
        sx={{
          flex: 1,
          minHeight: 0,
          display: 'grid',
          gridTemplateColumns: { xs: '1fr', md: '320px 1fr' },
        }}
      >
        <QueueRail
          loading={metadata.loading}
          rows={metadata.pageResults}
          summary={metadata.summary}
          sourceCounts={metadata.sourceCounts}
          filters={metadata.filters}
          setFilters={metadata.setFilters}
          titleFilterError={metadata.titleFilterError}
          reviewLevel={metadata.reviewLevel}
          setReviewLevel={metadata.setReviewLevel}
          levelCustomised={metadata.levelCustomised}
          runtimeHiddenCount={metadata.runtimeHiddenCount}
          ownerRejectionsUnavailable={metadata.ownerRejectionsUnavailable}
          chipFilter={metadata.chipFilter}
          onToggleChip={metadata.toggleChipFilter}
          onClearChip={metadata.clearChipFilter}
          page={metadata.page}
          totalPages={metadata.totalPages}
          pageSize={metadata.pageSize}
          setPage={metadata.setPage}
          setPageSize={metadata.setPageSize}
          filteredCount={metadata.filteredCount}
          rowState={metadata.spineCtx.rowState}
          isSelected={metadata.spineCtx.isSelected}
          onToggleSelect={metadata.spineCtx.onToggleSelect}
          onSelectPage={metadata.setSelection}
          onSelectAllMatching={metadata.selectAllMatching}
          onClearSelection={metadata.clearSelection}
          allMatchingSelected={metadata.allMatchingSelected}
          selectedCount={metadata.selectedIds.size}
          onRefresh={metadata.refresh}
          refetching={metadata.refetching}
          // Gated on the server's count, the same number the chip shows: the
          // set is resolved on the server ({stale: true}), so there is no
          // client-side list to check for emptiness.
          onRefetchStale={metadata.summary.stale > 0 ? onRefetchStale : undefined}
          onRefetchRow={(bookId) => {
            // One row goes straight through. The confirm in the shell exists
            // because a bulk refetch is thousands of calls to external
            // metadata providers; a single book is not worth a dialog.
            void metadata.refetchBooks([bookId]);
          }}
          onSearchRow={openSearch}
        />

        <Box sx={{ minWidth: 0, overflowY: 'auto' }}>
          {/*
            Always on screen: every view mode, chip or no chip, zero rows or
            thousands. Sticky inside this scroll container so it stays put while
            the spine scrolls; the opaque background keeps rows from showing
            through it.

            The bar under it is the reload after an apply (or any reload) while
            rows are still on screen, so the reviewer can see the list is about
            to change. It rides in the sticky header so it is visible however
            far down the page they are; with no rows on screen the spine shows
            its own loading state instead.
          */}
          <Box
            sx={{
              position: 'sticky',
              top: 0,
              zIndex: 2,
              bgcolor: 'background.paper',
              borderBottom: 1,
              borderColor: 'divider',
            }}
          >
            <SelectionBar
              testIdPrefix="main-"
              pageIds={metadata.pageResults.map((r) => r.book.id)}
              matchingCount={metadata.filteredCount}
              selectedCount={metadata.selectedIds.size}
              allMatchingSelected={metadata.allMatchingSelected}
              isSelected={metadata.spineCtx.isSelected}
              onSelectPage={metadata.setSelection}
              onSelectAllMatching={metadata.selectAllMatching}
              onClearSelection={metadata.clearSelection}
              disabled={metadata.loading}
              sx={{ px: 2, py: 1 }}
            />
            <Button
              size="small"
              onClick={() => keys.setHelpOpen(true)}
              data-testid="metadata-shortcuts-button"
              sx={{ position: 'absolute', right: 8, top: 8 }}
            >
              Keyboard (?)
            </Button>
            {metadata.loading && metadata.rows.length + metadata.groups.length > 0 && (
              <LinearProgress
                data-testid="metadata-refreshing"
                aria-label="Refreshing the review queue"
                sx={{ position: 'absolute', left: 0, right: 0, bottom: 0 }}
              />
            )}
          </Box>
          {/*
            Mirrors the Alert DupesPanel and RegroupPanel already render. Retry
            is wired to the lane's existing `refresh` -- the same one the rail's
            refresh button uses -- so a failed load has a way forward that does
            not require the reviewer to reload the page.
          */}
          {metadata.error && (
            <Alert
              severity="error"
              sx={{ m: 2 }}
              data-testid="metadata-error"
              action={
                <Button color="inherit" size="small" onClick={metadata.refresh}>
                  Retry
                </Button>
              }
            >
              {metadata.error}
            </Alert>
          )}
          <CompareSpine
            rows={metadata.rows}
            groups={metadata.groups}
            viewMode={viewMode}
            ctx={spineCtx}
            emptyMessage={LANES.metadata.emptyMessage}
            loading={metadata.loading || metadata.waitingOnApply}
            loadingMessage={
              metadata.waitingOnApply
                ? 'Applying… the list refreshes when the apply finishes.'
                : undefined
            }
            errored={!!metadata.error}
            candidates={candidatesCtx}
          />
        </Box>
      </Box>

      {seriesIds && (
        <SeriesSearchDialog
          ids={seriesIds}
          onClose={() => setSeriesIds(null)}
          held={
            !!metadata.selectionHoldReason ||
            seriesIds.length !== metadata.selectedIds.size ||
            seriesIds.some((id) => !metadata.selectedIds.has(id))
          }
          onQueued={(opId, ids) => {
            metadata.followApplyOps([opId], ids);
            toast(
              `Metadata apply queued for ${ids.length} books. Watch the bell for progress.`,
              'success'
            );
            metadata.clearSelection();
            setSeriesIds(null);
          }}
        />
      )}
      <ActionBar
        onSeriesSearch={setSeriesIds}
        selectedIds={metadata.selectedIds}
        applicableSelectedIds={metadata.applicableSelectedIds}
        searching={metadata.searching}
        bulkProgress={metadata.bulkProgress}
        onClearSelection={metadata.clearSelection}
        onSkipSelected={metadata.skipSelected}
        onRejectSelected={() => void metadata.rejectSelected()}
        selectionHoldReason={metadata.selectionHoldReason}
        pageActionHoldReason={metadata.pageActionHoldReason}
        onSearchSelected={(ids) =>
          void metadata.searchAgain(ids, (message) => Promise.resolve(window.confirm(message)))
        }
        highConfidenceIds={metadata.highConfidenceIds}
        allVisiblePendingIds={metadata.allVisiblePendingIds}
        unmatchedCount={unmatchedCount}
        applying={metadata.applying}
        dispatch={metadata.dispatch}
        confirm={(message) => Promise.resolve(window.confirm(message))}
        bulkApplyMode={metadata.bulkApplyMode}
        onBulkApplyModeChange={metadata.setBulkApplyMode}
        replaceConfirmSkipped={metadata.skipReplaceConfirm}
        onResetReplaceConfirm={metadata.resetReplaceConfirm}
      />

      {/*
        The manual-search escape hatch. Automatic fetching keys off a book's own
        tags, so it cannot rescue a book whose tags are the problem -- and the
        library has plenty: author fields holding a release-group tag, a studio
        name, or the book's own title. Those rows sit at no_match forever
        because every automatic retry asks the same wrong question. Until this
        was wired the only way to type a corrected query was a dialog on a
        different screen.
      */}
      <Dialog
        open={keys.helpOpen}
        onClose={() => keys.setHelpOpen(false)}
        data-testid="metadata-shortcut-help"
      >
        <DialogTitle>Keyboard shortcuts</DialogTitle>
        <DialogContent>
          <Stack spacing={1} sx={{ minWidth: 300 }}>
            {METADATA_SHORTCUTS.map((s) => (
              <Stack key={s.keys} direction="row" spacing={2} sx={{ justifyContent: 'space-between' }}>
                <Chip label={s.keys} size="small" variant="outlined" />
                <Typography variant="body2">{s.action}</Typography>
              </Stack>
            ))}
          </Stack>
        </DialogContent>
      </Dialog>
      {searchBook && (
        <MetadataSearchDialog
          open
          book={searchBook}
          onClose={() => setSearchBook(null)}
          onApplied={() => {
            // Fires when the background apply FINISHES, which is after the
            // dialog closed and possibly after the reviewer opened another
            // book's search -- so it must not touch searchBook (it used to
            // close the dialog here, which would now close the next book's).
            // The row's status and candidate both changed server-side; refresh
            // rather than patching one row, so the summary counts stay true.
            refreshSoon();
          }}
          toast={toast}
        />
      )}
    </>
  );
}
