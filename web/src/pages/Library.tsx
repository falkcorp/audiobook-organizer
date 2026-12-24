// file: web/src/pages/Library.tsx
// guid: 3f4a5b6c-7d8e-9f0a-1b2c-3d4e5f6a7b8c

import { useState, useEffect, useCallback, useMemo, useRef } from 'react';
import { useNavigate, useSearchParams } from 'react-router';
import {
  Box,
  Button,
  Dialog,
  DialogTitle,
  DialogContent,
  DialogActions,
  TextField,
  Chip,
  IconButton,
  Tooltip,
} from '@mui/material';
import RefreshIcon from '@mui/icons-material/Refresh';
import CachedIcon from '@mui/icons-material/Cached';
import { ViewMode } from '../components/audiobooks/SearchBar';
import { buildOverrides } from '../components/audiobooks/editOverrides';
import { useColumnConfig } from '../hooks/useColumnConfig';
import {
  defaultSortField,
  parseSortParam,
  resolveSortField,
  useLibraryFilters,
} from '../hooks/useLibraryFilters';
import { scopeColumnSorts } from '../config/columnDefinitions';
import { FilterTagBar } from '@mediacore/ui-kit';
import { PendingScanList } from '../components/library/PendingScanList';
import {
  useLibraryQuery,
  buildLibraryListOptions,
  libraryTagsParam,
} from '../hooks/useLibraryQuery';
import { useScopedTagFacets } from '../hooks/useScopedTagFacets';
import { appendTagTerm, removeTagTerm } from '../utils/tagQuery';
import { useLibraryScrollKeeper } from '../hooks/useLibraryScrollKeeper';
import { useLibrarySelection } from '../hooks/useLibrarySelection';
import { useToast } from '../components/toast/ToastProvider';
import { describeCombineFailure } from './libraryCombineToast';
import { keepForeignParams } from './libraryUrl';
import type { Audiobook } from '../types';
import { runOrganizeRollback } from './organizeRollback';
import { SortField, SortOrder } from '../types';
import { listFieldFilters, parseSearch, type ParsedSearch } from '../utils/searchParser';
import * as api from '../services/api';
import type { SavedFilterPreset } from '../services/api';
import { useSessionEvents } from '@mediacore/shell';
import {
  BOOK_CHANGED_TOPIC,
  createBookChangeBatcher,
  parseBookChange,
  type BookChangeBatcher,
} from '../services/bookChanges';
import { pollOperation } from '../utils/operationPolling';
import { useOperationsStore } from '../stores/useOperationsStore';
import { withOptimisticOperation } from '../utils/withOptimisticOperation';
import { STORAGE_KEYS } from '../lib/storageKeys';
import { LibraryToolbar } from '../components/library/LibraryToolbar';
import { FloatingSelectionBar } from '../components/library/FloatingSelectionBar';
import { SelectionContextMenu } from '../components/library/SelectionContextMenu';
import type { SelectionActionsInput } from '../components/library/selectionActions';
import { BatchToolbar } from '../components/BatchToolbar';
import { BookAudienceMenu } from '../components/audiobooks/BookAudienceMenu';
import {
  useContextMenu,
  type ContextMenuPosition,
} from '../components/common/contextMenu/useContextMenu';
import { useContentPreferences } from '../hooks/useContentPreferences';
import { LibraryBookGrid } from '../components/library/LibraryBookGrid';
import { LibraryDialogs } from '../components/library/LibraryDialogs';
import { ImportFolderDialog } from '../components/library/ImportFolderDialog';
import type {
  ImportPath,
  BulkActionResult,
  BulkActionProgress,
  DuplicateAction,
  DuplicateDialogState,
  OrganizeErrorState,
} from './libraryTypes';
import { evictOldestOpLogKey, MAX_OPERATION_LOG_KEYS } from './libraryOperationLogs';
import {
  describeBlockOutcome,
  describeDeleteBookError,
  isHasProgressRefusal,
  isProgressDiscardedBookKeptRefusal,
} from '../utils/deleteBookError';
import { describePermissionDenied } from '../utils/permissionError';
import {
  BOOK_OP_PENDING_REASON,
  useOperationTracker,
  type TrackedOpEnd,
} from '../modules/books/activity/OperationTrackerProvider';
import { usePurgeRun, type PurgeRunEnd } from '../hooks/usePurgeRun';
import { useSignInRequiredForAction } from '../hooks/useSignInRequiredForAction';
import { useCanOrganizeLibrary } from '../hooks/useCanOrganizeLibrary';
import { activityOpPath, pagePaths, bookPath } from '../lib/pagePaths';

// Types ImportPath, BulkActionResult, BulkActionProgress, DuplicateAction,
// DuplicateDialogState, OrganizeErrorState imported from './libraryTypes'

const convertApiBook = (book: api.Book): Audiobook => ({
  id: book.id,
  title: book.title,
  author: book.author_name || 'Unknown',
  narrator: book.narrator,
  series: book.series_name,
  series_number: book.series_position,
  genre: book.genre,
  language: book.language,
  publisher: book.publisher,
  edition: book.edition,
  description: book.description,
  audiobook_release_year: book.audiobook_release_year,
  year: book.audiobook_release_year || book.print_year,
  print_year: book.print_year,
  isbn10: book.isbn10,
  isbn13: book.isbn13,
  asin: book.asin,
  duration_seconds: book.duration,
  cover_url: book.cover_url,
  file_path: book.file_path,
  original_filename: book.original_filename,
  itunes_path: book.itunes_path,
  format: book.format || book.file_path.split('.').pop()?.toUpperCase() || 'Unknown',
  file_size_bytes: book.file_size,
  quality: book.quality,
  bitrate_kbps: book.bitrate,
  codec: book.codec,
  sample_rate_hz: book.sample_rate,
  channels: book.channels,
  bit_depth: book.bit_depth,
  file_hash: book.file_hash,
  is_primary_version: book.is_primary_version,
  version_group_id: book.version_group_id,
  version_notes: book.version_notes,
  created_at: book.created_at,
  updated_at: book.updated_at,
  library_state: book.library_state,
  metadata_review_status: book.metadata_review_status,
  metadata_updated_at: book.metadata_updated_at,
  last_written_at: book.last_written_at,
  marked_for_deletion: book.marked_for_deletion,
  marked_for_deletion_at: book.marked_for_deletion_at,
  original_file_hash: book.original_file_hash,
  organized_file_hash: book.organized_file_hash,
  organize_error: book.organize_error,
  work_id: book.work_id,
});

const buildHashCandidates = (book: Audiobook): string[] => {
  const hashes: string[] = [];
  if (book.file_hash) hashes.push(book.file_hash);
  if (book.original_file_hash) hashes.push(book.original_file_hash);
  if (book.organized_file_hash) hashes.push(book.organized_file_hash);
  return hashes;
};

// getResultLabel is defined in ./libraryTypes and used by LibraryDialogs

/** Page size used when the URL does not say otherwise. */
export const DEFAULT_ITEMS_PER_PAGE = 20;
/** Smallest page size the UI will accept. */
const MIN_ITEMS_PER_PAGE = 10;
/**
 * Largest page size that can be requested at all. Still 1000 — the dropdown's
 * top option remains fully functional when a user picks it deliberately.
 */
export const MAX_ITEMS_PER_PAGE = 1000;

/** Coerce any requested page size into [MIN, MAX]; NaN falls back to default. */
export function clampItemsPerPage(value: number): number {
  if (!Number.isFinite(value)) return DEFAULT_ITEMS_PER_PAGE;
  return Math.min(MAX_ITEMS_PER_PAGE, Math.max(MIN_ITEMS_PER_PAGE, value));
}

interface LibraryProps {
  defaultPreset?: 'fingerprints' | 'standard';
}

export const Library = ({ defaultPreset = 'standard' }: LibraryProps) => {
  const [searchParams, setSearchParams] = useSearchParams();
  const navigate = useNavigate();
  const { toast } = useToast();
  const initialSearch = searchParams.get('search') ?? '';
  const initialViewMode = (searchParams.get('view') as ViewMode) || ('grid' as ViewMode);
  // The user's explicit sort, or null for "none chosen". The sort actually in
  // effect (`sortBy`) is derived from it below, once filters and search exist.
  const initialSortChoice = parseSortParam(searchParams.get('sort'));
  const initialSortOrder =
    searchParams.get('order') === SortOrder.Descending ? SortOrder.Descending : SortOrder.Ascending;
  const initialPage = Math.max(
    1,
    parseInt(searchParams.get('page') || localStorage.getItem(STORAGE_KEYS.LIBRARY_PAGE) || '1', 10)
  );
  // Page size on first render. The URL is the ONLY source.
  //
  // The old form read `?limit=` and localStorage as one interchangeable
  // fallback chain. That looks like it makes a remembered page size sticky, and
  // it was reported as doing exactly that — but it does not, and the difference
  // is the reason this line changed.
  //
  // Traced with a mock that records every requested limit, localStorage seeded
  // to 1000, on unmodified code, 3/3 runs:
  //
  //     requested limits = ["1000", "20"]      cards rendered = 20
  //     final URL        = ?page=1             (no limit)
  //
  // The remembered 1000 seeds initial state, fires a request for a thousand
  // books, and is then immediately overwritten by the URL-sync effect below —
  // which reads `searchParams.get('limit') || '20'` and has no localStorage
  // fallback of its own. So the restore path has been dead for as long as that
  // effect has existed. Its only surviving effect is one wasted 1000-row query
  // against the full library on every single library load, superseded
  // before a card of it is ever painted.
  //
  // Dropping the localStorage read therefore changes no rendered output at all;
  // it deletes the wasted request and makes the code state what the app already
  // does. The dropdown's write to that key is now vestigial and is left alone
  // deliberately — removing it is a separate change, and this one is a fix for
  // a freeze.
  //
  // Explicit `?limit=N` is untouched and still honoured to MAX_ITEMS_PER_PAGE:
  // choosing 1000 from the dropdown writes ?limit=1000 and renders 1000 cards.
  // It is a slow page (~2,500ms / ~880ms TBT unthrottled; ~14,000ms / ~8,700ms TBT
  // at 4x — see library-load-perf.spec.ts axis A) but it is visible in the
  // address bar, survives a bookmark, and was asked for.
  const initialItemsPerPage = clampItemsPerPage(parseInt(searchParams.get('limit') || '', 10));
  const [searchQuery, setSearchQuery] = useState(initialSearch);
  const [debouncedSearch, setDebouncedSearch] = useState('');
  const [viewMode, setViewMode] = useState<ViewMode>(initialViewMode);
  const [sortChoice, setSortChoice] = useState<SortField | null>(initialSortChoice);
  const [sortOrder, setSortOrder] = useState<SortOrder>(initialSortOrder);
  const [page, setPage] = useState(initialPage);
  const [itemsPerPage, setItemsPerPage] = useState(initialItemsPerPage);
  const [editingAudiobook, setEditingAudiobook] = useState<Audiobook | null>(null);
  const [batchEditOpen, setBatchEditOpen] = useState(false);
  const [versionManagementOpen, setVersionManagementOpen] = useState(false);
  const [versionManagingAudiobook, setVersionManagingAudiobook] = useState<Audiobook | null>(null);

  const {
    filterOpen,
    setFilterOpen,
    filters,
    handleFiltersChange: baseHandleFiltersChange,
    selectedTags,
    setSelectedTags,
    handleTagFilterChange,
    refreshTags,
    availableAuthors,
    availableSeries,
    availableGenres,
    availableLanguages,
    availableTags,
    getActiveFilterCount,
    seriesNameById,
  } = useLibraryFilters({ searchParams, onFiltersChange: () => setPage(1) });
  const [parsedSearch, setParsedSearch] = useState<ParsedSearch>(() => parseSearch(initialSearch));
  // The debounced twin of `parsedSearch`, moved by the same timer as
  // `debouncedSearch` so the two never disagree about what is being searched.
  // See the debounce effect below for why this exists.
  const [debouncedParsedSearch, setDebouncedParsedSearch] = useState<ParsedSearch>(() =>
    parseSearch(initialSearch)
  );
  // The sort in effect: the explicit choice when this view can offer it,
  // otherwise this view's default. A null choice follows the default as it
  // changes, so a series view drops to title once a search is typed, and a
  // series_position choice drops to title once the series chip is removed.
  // Keyed off the DEBOUNCED free text, the same text useLibraryQuery sends, so
  // a request's sort and its search always change together. sortDefault is
  // also what the URL write compares against, so read and write agree.
  const sortSearchText = debouncedParsedSearch.freeText;
  const sortDefault = defaultSortField(filters.seriesId, sortSearchText);
  const sortBy = resolveSortField(sortChoice, filters.seriesId, sortSearchText);
  const [bulkTagDialogOpen, setBulkTagDialogOpen] = useState(false);
  const [bulkRatingDialogOpen, setBulkRatingDialogOpen] = useState(false);

  // Saved filter presets (USER-QUICK-FILTERS)
  const [savedPresets, setSavedPresets] = useState<SavedFilterPreset[]>([]);
  const [presetDialogOpen, setPresetDialogOpen] = useState(false);
  const [presetDialogName, setPresetDialogName] = useState('');
  const [editingPresetId, setEditingPresetId] = useState<string | null>(null);

  useEffect(() => {
    api
      .getSavedFilterPresets()
      .then(setSavedPresets)
      .catch((err) => {
        console.error('Failed to load saved filter presets:', err);
      });
  }, []);

  const handleOpenSavePresetDialog = useCallback(() => {
    setEditingPresetId(null);
    setPresetDialogName('');
    setPresetDialogOpen(true);
  }, []);

  const handleOpenRenamePresetDialog = useCallback((preset: SavedFilterPreset) => {
    setEditingPresetId(preset.id);
    setPresetDialogName(preset.name);
    setPresetDialogOpen(true);
  }, []);

  const handleClosePresetDialog = useCallback(() => {
    setPresetDialogOpen(false);
  }, []);

  const handleConfirmPresetDialog = useCallback(async () => {
    const name = presetDialogName.trim();
    if (!name) return;
    let updated: SavedFilterPreset[];
    if (editingPresetId) {
      updated = savedPresets.map((p) => (p.id === editingPresetId ? { ...p, name } : p));
    } else {
      const newPreset: SavedFilterPreset = {
        id:
          typeof crypto !== 'undefined' && 'randomUUID' in crypto
            ? crypto.randomUUID()
            : `preset-${Date.now()}-${Math.random().toString(36).slice(2)}`,
        name,
        filters,
        selectedTags,
      };
      updated = [...savedPresets, newPreset];
    }
    try {
      await api.saveSavedFilterPresets(updated);
      setSavedPresets(updated);
      setPresetDialogOpen(false);
      toast(editingPresetId ? 'Preset renamed' : 'Filter preset saved', 'success');
    } catch (err) {
      console.error('Failed to save filter preset:', err);
      toast('Failed to save filter preset', 'error');
    }
  }, [presetDialogName, editingPresetId, savedPresets, filters, selectedTags, toast]);

  const handleApplyPreset = useCallback(
    (preset: SavedFilterPreset) => {
      baseHandleFiltersChange(preset.filters);
      if (preset.selectedTags) {
        setSelectedTags(preset.selectedTags);
      }
    },
    [baseHandleFiltersChange, setSelectedTags]
  );

  const handleDeletePreset = useCallback(
    async (preset: SavedFilterPreset) => {
      const updated = savedPresets.filter((p) => p.id !== preset.id);
      try {
        await api.saveSavedFilterPresets(updated);
        setSavedPresets(updated);
        toast('Filter preset deleted', 'success');
      } catch (err) {
        console.error('Failed to delete filter preset:', err);
        toast('Failed to delete filter preset', 'error');
      }
    },
    [savedPresets, toast]
  );

  // Column config
  const {
    columns: columnDefs,
    visibleColumnIds,
    columnWidths,
    toggleColumn,
    resizeColumn,
    resetToDefaults: resetColumnsToDefaults,
  } = useColumnConfig(defaultPreset);
  // The "Series #" header sorts by series_position, which needs a series filter.
  const scopedColumnDefs = useMemo(
    () => scopeColumnSorts(columnDefs, filters.seriesId !== undefined),
    [columnDefs, filters.seriesId]
  );

  // Import path management
  const [importPaths, setImportPaths] = useState<ImportPath[]>([]);
  const [importPathsExpanded, setImportPathsExpanded] = useState(false);
  const [addPathDialogOpen, setAddPathDialogOpen] = useState(false);
  const addPathGate = useSignInRequiredForAction();
  const [newImportPath, setNewImportPath] = useState('');
  const [showServerBrowser, setShowServerBrowser] = useState(false);
  const [systemStatus, setSystemStatus] = useState<api.SystemStatus | null>(null);
  const [organizeRunning, setOrganizeRunning] = useState(false);
  const [activeScanOp, setActiveScanOp] = useState<api.Operation | null>(null);
  const [activeOrganizeOp, setActiveOrganizeOp] = useState<api.Operation | null>(null);

  const [storageDrawerOpen, setStorageDrawerOpen] = useState(false);
  const [operationLogs, setOperationLogs] = useState<
    Record<
      string,
      {
        level: string;
        message: string;
        details?: string;
        timestamp: number;
        expanded?: boolean;
      }[]
    >
  >({});
  const logContainerRefs = useRef<Record<string, HTMLDivElement | null>>({});
  const bulkOrganizeCancelRef = useRef(false);
  const [softDeletedExpanded, setSoftDeletedExpanded] = useState(false);
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false);
  const [bookPendingDelete, setBookPendingDelete] = useState<Audiobook | null>(null);
  // blockHash starts OFF: a blocked hash makes the scanner skip that file for
  // good, which is wrong for a delete whose file another book still uses (a
  // duplicate or a merge group). The user opts in.
  const [deleteOptions, setDeleteOptions] = useState({
    softDelete: true,
    blockHash: false,
  });
  const [deleteInProgress, setDeleteInProgress] = useState(false);
  const [purgeDialogOpen, setPurgeDialogOpen] = useState(false);
  // Read by the purge's "ended" handler, which outlives the dialog's renders.
  const purgeDialogOpenRef = useRef(false);
  useEffect(() => {
    purgeDialogOpenRef.current = purgeDialogOpen;
  }, [purgeDialogOpen]);
  const [purgingBookId, setPurgingBookId] = useState<string | null>(null);
  // A trashed book whose "Purge now" was refused for its listening progress:
  // the trash section opens the discard confirmation for it.
  const [discardPrompt, setDiscardPrompt] = useState<Audiobook | null>(null);
  const [discardingBookId, setDiscardingBookId] = useState<string | null>(null);
  const [restoringBookId, setRestoringBookId] = useState<string | null>(null);
  const [batchDeleteDialogOpen, setBatchDeleteDialogOpen] = useState(false);
  const [batchDeleteInProgress, setBatchDeleteInProgress] = useState(false);
  const [batchRestoreInProgress, setBatchRestoreInProgress] = useState(false);
  const [mergeDialogOpen, setMergeDialogOpen] = useState(false);
  const [combineDialogOpen, setCombineDialogOpen] = useState(false);
  const [combineInProgress, setCombineInProgress] = useState(false);
  const [combineOverrideTitle, setCombineOverrideTitle] = useState('');
  const [combineOverrideAuthor, setCombineOverrideAuthor] = useState('');
  const [combineOverrideNarrator, setCombineOverrideNarrator] = useState('');
  const seesEverything = useContentPreferences().prefs?.sees_everything ?? false;
  const [batchPlaylistOpen, setBatchPlaylistOpen] = useState(false);
  const [mergePrimaryId, setMergePrimaryId] = useState<string>('');
  // pendingFetchOpId tracks the in-flight metadata fetch so we can
  // auto-open the review dialog when it completes.
  const [pendingFetchOpId, setPendingFetchOpId] = useState<string | null>(null);
  const [mergeInProgress, setMergeInProgress] = useState(false);
  const streamStateRef = useRef<'open' | 'reconnecting' | null>(null);

  const [importFileDialogOpen, setImportFileDialogOpen] = useState(false);
  const [importFilePath, setImportFilePath] = useState('');
  const [importFilePaths, setImportFilePaths] = useState<string[]>([]);
  // Defaults OFF. Until 2026-08-25 the server decoded `organize` and ignored
  // it, so this defaulting to ON was harmless. Now that it is honored, an ON
  // default would move files on disk for every import — including the bulk
  // path below, which maps it over every selected file — without anyone
  // choosing that. Organizing on import is opt-in.
  const [importFileOrganize, setImportFileOrganize] = useState(false);
  const [importFileInProgress, setImportFileInProgress] = useState(false);
  const [manualImportDialogOpen, setManualImportDialogOpen] = useState(false);
  const [importFolderDialogOpen, setImportFolderDialogOpen] = useState(false);
  const [manualImportPath, setManualImportPath] = useState('');
  const [manualImportError, setManualImportError] = useState<string | null>(null);
  const [manualImportInProgress, setManualImportInProgress] = useState(false);
  const [manualImportOp, setManualImportOp] = useState<api.OperationV2 | null>(null);

  // Per-action loading states for dynamic UI
  const [scanningAll, setScanningAll] = useState(false);
  const [scanningPathId, setScanningPathId] = useState<string | null>(null);
  const [removingPathId, setRemovingPathId] = useState<string | null>(null);

  const [bulkSearchOpen, setBulkSearchOpen] = useState(false);
  const [bulkOrganizeDialogOpen, setBulkOrganizeDialogOpen] = useState(false);
  const [bulkOrganizeInProgress, setBulkOrganizeInProgress] = useState(false);
  const [bulkOrganizeProgress, setBulkOrganizeProgress] = useState<BulkActionProgress | null>(null);
  const [bulkWriteBackDialogOpen, setBulkWriteBackDialogOpen] = useState(false);
  const [bulkWriteBackInProgress, setBulkWriteBackInProgress] = useState(false);
  const [bulkWriteBackRename, setBulkWriteBackRename] = useState(false);
  const [bulkWriteBackForce, setBulkWriteBackForce] = useState(false);
  const [bulkWriteBackResult, setBulkWriteBackResult] = useState<api.BatchWriteBackResponse | null>(
    null
  );
  const [bulkSaveAllDialogOpen, setBulkSaveAllDialogOpen] = useState(false);
  const [bulkSaveAllEstimate] = useState<number | null>(null);
  const [bulkSaveAllRename, setBulkSaveAllRename] = useState(false);
  // Renaming files needs library.organize on top of library.edit_metadata; the
  // server refuses the request otherwise, so the toggles are not offered and the
  // flag is never sent without it.
  const canOrganize = useCanOrganizeLibrary();
  const [bulkSaveAllStarting, setBulkSaveAllStarting] = useState(false);
  const [duplicateDialog, setDuplicateDialog] = useState<DuplicateDialogState | null>(null);
  const duplicateResolverRef = useRef<((action: DuplicateAction) => void) | null>(null);
  const [bulkOrganizeError, setBulkOrganizeError] = useState<OrganizeErrorState | null>(null);
  const bulkOrganizeSnapshotRef = useRef<Map<string, Audiobook>>(new Map());
  const pollingCleanupRef = useRef<(() => void) | null>(null);
  const manualImportPollCleanupRef = useRef<(() => void) | null>(null);

  // Cleanup polling on unmount
  useEffect(() => {
    return () => {
      if (pollingCleanupRef.current) {
        pollingCleanupRef.current();
        pollingCleanupRef.current = null;
      }
      if (manualImportPollCleanupRef.current) {
        manualImportPollCleanupRef.current();
        manualImportPollCleanupRef.current = null;
      }
    };
  }, []);

  // Historical hydration of the running operations' logs
  useEffect(() => {
    // Hydrate UI from v2 store on reload (UOS-13: no v1 getActiveOperations call).
    // The store is already populated via SSE + loadFromServer at app level.
    (async () => {
      const active = useOperationsStore.getState().activeOperations;
      for (const op of active) {
        const partial: api.Operation = {
          id: op.id,
          type: op.type,
          status: op.status,
          progress: op.progress,
          total: op.total,
          message: op.message,
          created_at: new Date().toISOString(),
        } as api.Operation;
        if (op.type === 'scan') setActiveScanOp(partial);
        if (op.type === 'organize') setActiveOrganizeOp(partial);
        // Hydrate historical tail logs (last 100)
        try {
          const hist = await api.getOperationLogsTail(op.id, 100);
          if (hist && hist.length) {
            setOperationLogs((prev) => {
              const capped = evictOldestOpLogKey(prev, op.id, MAX_OPERATION_LOG_KEYS);
              return {
                ...capped,
                [op.id]: hist.map((h: api.OperationLog) => ({
                  level: h.level,
                  message: h.message,
                  details: h.details,
                  timestamp: Date.parse(h.created_at) || Date.now(),
                })),
              };
            });
          }
        } catch (_e) {
          // ignore hydration errors
        }
      }
    })();
  }, []);

  // Reset loading states when operations complete (reload handled after loadAudiobooks definition)
  useEffect(() => {
    if (activeScanOp?.status === 'completed' || activeScanOp?.status === 'failed') {
      setScanningAll(false);
      setScanningPathId(null);
    }
  }, [activeScanOp?.status]);

  useEffect(() => {
    if (activeOrganizeOp?.status === 'completed' || activeOrganizeOp?.status === 'failed') {
      setOrganizeRunning(false);
    }
  }, [activeOrganizeOp?.status]);

  // Auto-scroll effect when logs update (placed at component top-level, not inside JSX)
  useEffect(() => {
    Object.entries(logContainerRefs.current).forEach(([, el]) => {
      if (!el) return;
      const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 20;
      if (atBottom) {
        el.scrollTop = el.scrollHeight;
      }
    });
  }, [operationLogs]);

  // Debounce the search query AND its parsed form together.
  //
  // `debouncedSearch` alone was not enough, and was in fact dead code on the
  // path that matters. useLibraryQuery does:
  //
  //     const searchText = parsedSearch ? parsedSearch.freeText : debouncedSearch;
  //
  // so as soon as a search parses (i.e. always, once you type), the debounced
  // value is ignored and the RAW parsed value is used — and `parsedSearch` sits
  // in that hook's useCallback dep array, so `loadAudiobooks` was recreated on
  // every keystroke. Result: one full query per character. Typing "Foundation"
  // fired ten searches of the whole library.
  //
  // Moving both from the same timer keeps them consistent; debouncing only one
  // would let the free text and the field filters disagree mid-flight.
  useEffect(() => {
    const timer = setTimeout(() => {
      setDebouncedSearch(searchQuery);
      setDebouncedParsedSearch(parsedSearch);
    }, 300);

    return () => {
      if (timer) clearTimeout(timer);
    };
  }, [searchQuery, parsedSearch]);

  const isInitialMount = useRef(true);
  useEffect(() => {
    if (isInitialMount.current) {
      isInitialMount.current = false;
      return;
    }
    setPage(1);
  }, [searchQuery, filters, selectedTags, sortBy, sortOrder, itemsPerPage]);

  // Sync state FROM URL when user navigates (back/forward) or edits URL directly
  // The URL query string this component last wrote, used to tell our own echo
  // apart from a real external navigation.
  //
  // This replaces a one-shot `isInternalUpdate` boolean that got permanently
  // stuck at `true`, making every sidebar filter link a no-op. The write effect
  // below lists `setSearchParams` in its deps, and react-router rebuilds that
  // callback whenever `location.search` changes — so the effect re-fired on URL
  // changes it had not caused, re-arming the flag each time. Once it wrote an
  // identical query string, `location.search` stopped changing, the sync effect
  // stopped running, and nothing ever cleared the flag again. Every subsequent
  // external navigation was then swallowed as a phantom "internal echo".
  //
  // Comparing the actual query string is idempotent, so repeated writes of the
  // same URL are harmless and a genuinely different URL always gets through.
  const lastWrittenSearch = useRef<string | null>(null);
  useEffect(() => {
    // Explicit full-reset request (Sidebar's "All Books" link uses
    // /library?reset=1). Checked BEFORE the echo guard below so a reset
    // request can never be swallowed as an internal echo of a prior
    // filter/search/sort change — that swallow is what previously
    // left tag (and other) filters "stuck" after clicking All Books.
    if (searchParams.get('reset') === '1') {
      setPage(1);
      setSearchQuery('');
      setSortChoice(null);
      setSortOrder(SortOrder.Ascending);
      setViewMode('grid');
      setItemsPerPage(DEFAULT_ITEMS_PER_PAGE);
      setSelectedTags([]);
      baseHandleFiltersChange({});
      lastWrittenSearch.current = '';
      setSearchParams(new URLSearchParams(), { replace: true });
      return;
    }
    // Our own echo — the URL already says what we last wrote, so there is
    // nothing to read back. Deliberately does NOT clear the ref: the write
    // effect can fire repeatedly with the same params, and consuming the
    // marker here is exactly what let the old boolean get stuck.
    if (searchParams.toString() === lastWrittenSearch.current) {
      return;
    }
    const urlPage = Math.max(
      1,
      parseInt(
        searchParams.get('page') || localStorage.getItem(STORAGE_KEYS.LIBRARY_PAGE) || '1',
        10
      )
    );
    const urlSearch = searchParams.get('search') ?? '';
    const urlSortChoice = parseSortParam(searchParams.get('sort'));
    const urlOrder =
      searchParams.get('order') === SortOrder.Descending
        ? SortOrder.Descending
        : SortOrder.Ascending;
    const urlView = (searchParams.get('view') as ViewMode) || 'grid';
    // Clamped at BOTH ends, same as initialItemsPerPage. This line previously
    // only had a lower bound, so `?limit=50000` on a hand-edited or shared
    // link walked straight past the ceiling the initial-state clamp exists to
    // enforce — the sync effect runs on the very first commit, so it was
    // reachable on load and not merely on later navigation.
    const urlLimit = clampItemsPerPage(
      parseInt(searchParams.get('limit') || String(DEFAULT_ITEMS_PER_PAGE), 10)
    );

    // `tag` repeats (`?tag=a&tag=b`): every selected tag is in the URL, not the first.
    const urlTags = searchParams.getAll('tag').filter(Boolean);

    if (urlPage !== page) setPage(urlPage);
    if (urlSearch !== searchQuery) setSearchQuery(urlSearch);
    if (urlSortChoice !== sortChoice) setSortChoice(urlSortChoice);
    if (urlOrder !== sortOrder) setSortOrder(urlOrder);
    if (urlView !== viewMode) setViewMode(urlView);
    if (urlLimit !== itemsPerPage) setItemsPerPage(urlLimit);
    if (urlTags.join('\u0000') !== selectedTags.join('\u0000')) setSelectedTags(urlTags);
  }, [searchParams]); // eslint-disable-line react-hooks/exhaustive-deps

  // The query string as of the END of the last commit. Advanced only by the
  // tracker effect below the write effect, never by the write effect itself,
  // so the write effect always observes the pre-navigation value on the render
  // a navigation arrives. See the comment inside that effect.
  const seenSearch = useRef(searchParams.toString());

  const prevPageRef = useRef(page);
  useEffect(() => {
    // Do not write while an unconsumed external URL change is pending.
    //
    // This effect rebuilds the whole param set from scratch, so it can only
    // ever emit a CORRECT url when component state has caught up with the
    // URL. `filters` comes from useLibraryFilters({ searchParams, ... }), so
    // it changes identity on the very render the URL changes — which fired
    // this effect one render too early, before the read effect's setState
    // had landed. It then emitted a URL built from the previous state:
    // clicking a sidebar filter went
    //
    //   ?page=1  ->  ?search=read_status:finished  ->  ?page=1  ->  ?search=…&page=1
    //                                                  ^^^^^^^ filter thrown away
    //
    // Reproduced 2-5 times in 8 webkit runs.
    //
    // The signal is effect ORDER, not any single value. `seenSearch` is
    // advanced by a tracker effect declared AFTER this one, so within a commit
    // where the URL changed this still reads the PREVIOUS url. That makes
    // `urlChangedUnderUs` true exactly on the render react-router handed us a
    // new query string — the render on which our state is by definition one
    // step behind it. `lastWrittenSearch` then distinguishes an external
    // navigation (skip; the read effect owns this render) from our own echo
    // (proceed; rewriting what we just wrote is idempotent).
    //
    // Stamping a ref from inside the read effect does NOT work, and was the
    // first attempt: that stamp lands in the same commit, immediately before
    // this effect runs, so the guard passes while state is still stale.
    //
    // Skipping is safe: the read effect's ingest changes state, which re-fires
    // this effect on the next render with the values it needs.
    //
    // ON THE MISSING `searchParams` DEPENDENCY (the disable at the bottom):
    // reading a value without depending on it is the POINT here. This effect
    // must run when state changes and compare against whatever the URL says at
    // that moment; adding `searchParams` to the array would also make it run on
    // every URL change, including its own echo — on which `urlChangedUnderUs`
    // is true but the second condition is false, so it would fall through and
    // rewrite identical params.
    //
    // That variant was measured, not assumed: with `searchParams` added to the
    // array, library-sidebar-filters.spec.ts ran 36/36 green on webkit
    // (9 tests x 4 repeats). So it does not break THIS spec. It was still not
    // adopted, because this effect owns URL writes for the whole Library page
    // and one spec file is not evidence about the rest of it. If you want that
    // form, verify it page-wide first.
    const currentSearch = searchParams.toString();
    const urlChangedUnderUs = currentSearch !== seenSearch.current;
    if (urlChangedUnderUs && currentSearch !== lastWrittenSearch.current) {
      return;
    }

    // Rebuilt from state, except for keys this page does not own: a link that
    // carries one keeps it (see libraryUrl.ts).
    const params = new URLSearchParams();
    keepForeignParams(searchParams, params);

    if (searchQuery) params.set('search', searchQuery);
    if (filters.author) params.set('author', filters.author);
    if (filters.series) params.set('series', filters.series);
    if (filters.genre) params.set('genre', filters.genre);
    if (filters.language) params.set('language', filters.language);
    if (filters.libraryState) params.set('state', filters.libraryState);
    if (filters.versionGroupId) params.set('version_group_id', filters.versionGroupId);
    if (filters.isPrimaryVersion === false) params.set('is_primary_version', 'false');
    // Written back like every other URL-owned filter: this effect rebuilds the
    // query string from state, so a param it does not write is stripped on the
    // first page change and the series link's narrowing silently disappears.
    if (filters.seriesId !== undefined) params.set('series_id', String(filters.seriesId));
    // Omitted only when it is this view's default, which is what the read side
    // assumes for an absent `sort`. Comparing against Title alone dropped an
    // explicit title sort from a series view, which then reloaded in series order.
    if (sortBy !== sortDefault) params.set('sort', sortBy);
    if (sortOrder !== SortOrder.Ascending) params.set('order', sortOrder);
    if (viewMode !== 'grid') params.set('view', viewMode);
    params.set('page', page.toString());
    if (itemsPerPage !== DEFAULT_ITEMS_PER_PAGE) params.set('limit', itemsPerPage.toString());
    for (const tag of selectedTags) params.append('tag', tag);
    // The preset filters (fingerprints, covers, ISBN, import path, flagged
    // duplicates). They were read on arrival but never written, so this rebuild
    // stripped them from the address bar on the first state change -- and
    // useLibraryFilters re-reads the URL on every change, so the filter itself
    // went with them.
    if (filters.hasFileErrors) params.set('has_file_errors', 'true');
    if (filters.fingerprintStatus) params.set('fingerprint_status', filters.fingerprintStatus);
    if (filters.coveragePercentMin !== undefined && !Number.isNaN(filters.coveragePercentMin)) {
      params.set('coverage_percent_min', String(filters.coveragePercentMin));
    }
    if (filters.coveragePercentMax !== undefined && !Number.isNaN(filters.coveragePercentMax)) {
      params.set('coverage_percent_max', String(filters.coveragePercentMax));
    }
    if (filters.missingCovers) params.set('missing_covers', 'true');
    if (filters.inImportPath) params.set('in_import_path', 'true');
    if (filters.noIsbn) params.set('no_isbn', 'true');
    if (filters.duplicatesFlagged) params.set('duplicates_flagged', 'true');

    // Push a new history entry when page changes so back button works;
    // replace for other changes (search typing, etc.) to avoid history spam.
    const pageChanged = prevPageRef.current !== page;
    prevPageRef.current = page;
    lastWrittenSearch.current = params.toString();
    setSearchParams(params, { replace: !pageChanged });
    localStorage.setItem(STORAGE_KEYS.LIBRARY_PAGE, page.toString());
    // `searchParams` is read as a guard, not depended on — see "ON THE MISSING
    // `searchParams` DEPENDENCY" above. Suppressed with eslint-disable-LINE
    // rather than -next-line: the explanation needs more than one line, and a
    // continuation comment between a -next-line directive and its target makes
    // the directive apply to the comment instead, silently suppressing nothing.
  }, [
    filters,
    itemsPerPage,
    page,
    searchQuery,
    selectedTags,
    setSearchParams,
    sortBy,
    sortDefault,
    sortOrder,
    viewMode,
  ]); // eslint-disable-line react-hooks/exhaustive-deps

  // MUST stay declared after the write effect above. Effects run in
  // declaration order within a commit, so keeping this last is what lets that
  // effect see the pre-navigation query string. It is also deliberately its
  // own effect rather than a line inside the writer: the writer does not run
  // on every commit, and if it fell behind by a commit it would skip the next
  // legitimate write. This runs on every searchParams change, so it cannot.
  useEffect(() => {
    seenSearch.current = searchParams.toString();
  }, [searchParams]);

  // SearchBar re-parses its value on mount and hands back a NEW ParsedSearch
  // object that is semantically identical to the one this state was seeded
  // with. Storing it changed `parsedSearch`'s identity, which recreated
  // `buildFieldFilters`, which recreated `loadAudiobooks`, which re-fired the
  // "load when filters change" effect — a second, identical offset=0 request
  // issued before the first had resolved. When that second response landed
  // while the user was clicking, the re-render detached the pagination button
  // mid-click and the click was silently lost.
  //
  // Bail out when the parsed value has not actually changed. Returning `prev`
  // from the updater makes React skip the re-render entirely, so the identity
  // chain never starts.
  const handleParsedSearchChange = useCallback((next: ParsedSearch) => {
    setParsedSearch((prev) => (JSON.stringify(prev) === JSON.stringify(next) ? prev : next));
  }, []);

  const buildFieldFilters = useCallback(() => {
    const fieldFilters: Array<{
      field: string;
      value: string;
      negated: boolean;
      quoted?: boolean;
    }> = [];
    // Sidebar picks are exact names chosen from a list, so they go quoted
    // (literal): a name containing * or starting with / must never be read
    // as a wildcard or a regex.
    if (filters.author)
      fieldFilters.push({ field: 'author', value: filters.author, negated: false, quoted: true });
    if (filters.series)
      fieldFilters.push({ field: 'series', value: filters.series, negated: false, quoted: true });
    if (filters.genre)
      fieldFilters.push({ field: 'genre', value: filters.genre, negated: false, quoted: true });
    if (filters.language)
      fieldFilters.push({
        field: 'language',
        value: filters.language,
        negated: false,
        quoted: true,
      });
    if (filters.versionGroupId)
      fieldFilters.push({
        field: 'version_group_id',
        value: filters.versionGroupId,
        negated: false,
        quoted: true,
      });
    // A query the server must read whole travels as `search=`: listFieldFilters
    // then adds nothing, so its terms are not applied a second time.
    fieldFilters.push(...listFieldFilters(parsedSearch));
    return fieldFilters;
  }, [filters, parsedSearch]);

  const {
    audiobooks,
    setAudiobooks,
    totalCount,
    loading,
    loadError,
    isRetrying,
    totalPages,
    softDeletedBooks,
    softDeletedCount,
    softDeletedBreakdown,
    pendingFileRemovals,
    waitingFileRecords,
    softDeletedLoading,
    loadAudiobooks,
    loadSoftDeleted,
    clearLibraryCache,
    cancelLoad,
    applyBooksChanged,
    newBooksCount,
    showNewBooks,
  } = useLibraryQuery({
    page,
    itemsPerPage,
    debouncedSearch,
    // Debounced: this drives network requests. The raw `parsedSearch` still
    // feeds SearchBar's own UI, which must react immediately as you type.
    parsedSearch: debouncedParsedSearch,
    filters,
    selectedTags,
    sortBy,
    sortOrder,
    activeScanOp,
    activeOrganizeOp,
    setImportPaths,
    navigate,
    toast,
    buildFieldFilters,
    convertBook: convertApiBook,
  });

  // Browse-by-Tag chips, scoped to the CURRENT results (owner 2026-10-06:
  // "The tag chips should be scoped to current results, otherwise they're
  // useless"). Counted over exactly the request the list ran: the same
  // buildLibraryListOptions the list hook sends to getBooks.
  const tagFacetListOptions = useMemo(
    () =>
      buildLibraryListOptions({
        debouncedSearch,
        parsedSearch: debouncedParsedSearch,
        filters,
        selectedTags,
        sortBy,
        sortOrder,
        fieldFilters: buildFieldFilters(),
      }),
    [
      debouncedSearch,
      debouncedParsedSearch,
      filters,
      selectedTags,
      sortBy,
      sortOrder,
      buildFieldFilters,
    ]
  );
  const scopedTagFacets = useScopedTagFacets(tagFacetListOptions);
  // No library-wide fallback: those counts describe a different set of books
  // (every tag row, trashed and non-primary copies included), which is the
  // exact complaint this panel fixes. Nothing renders until the first scoped
  // answer, and a failed query says so instead of showing another query's chips.
  const tagCloudTags = scopedTagFacets.tags ?? [];
  // A chip is "on" when its tag narrows the current request — selected via
  // the sidebar, or a `tag:` term in the search box.
  const tagCloudSelected = useMemo(
    () => libraryTagsParam(selectedTags, parsedSearch) ?? [],
    [selectedTags, parsedSearch]
  );
  // Chip click: an added tag is appended to the search text as `tag:"x"`
  // (narrowing the current query); a removed one is taken out of wherever it
  // came from — the sidebar selection or the search text.
  const handleTagCloudChange = useCallback(
    (next: string[]) => {
      const nextSet = new Set(next);
      const added = next.filter((t) => !tagCloudSelected.includes(t));
      const removed = tagCloudSelected.filter((t) => !nextSet.has(t));
      const removedSelected = removed.filter((t) => selectedTags.includes(t));
      if (removedSelected.length > 0) {
        handleTagFilterChange(selectedTags.filter((t) => !removedSelected.includes(t)));
      }
      const removedFromQuery = removed.filter((t) => !selectedTags.includes(t));
      if (added.length > 0 || removedFromQuery.length > 0) {
        setSearchQuery((q) => {
          let out = q;
          for (const t of removedFromQuery) out = removeTagTerm(out, t);
          for (const t of added) out = appendTagTerm(out, t);
          return out;
        });
      }
    },
    [tagCloudSelected, selectedTags, handleTagFilterChange]
  );
  const tagCloudError = scopedTagFacets.error ? "Couldn't load tags for these results." : undefined;
  // Constant on purpose: whether the cloud is EMPTY is TagCloud's call, made on
  // the tags it will actually display (it hides dedup:* / metadata:source:*).
  // Deciding it here from the raw answer left an all-hidden answer showing
  // neither chips nor message.
  const tagCloudEmptyMessage = 'No tags in these results.';

  // Cancelling a slow load also clears the active tag filter — a slow tag
  // filter is exactly the case a user is likely cancelling out of, and
  // leaving it selected would just re-trigger the same slow query on the
  // next render. Tag chips put their tags in the search text (`tag:"x"`), so
  // those terms are cleared too — otherwise a chip-added tag would survive the
  // cancel that a sidebar-selected one does not.
  const handleCancelLoad = useCallback(() => {
    cancelLoad();
    handleTagFilterChange([]);
    setSearchQuery((q) => {
      const parsedTags = libraryTagsParam([], parseSearch(q)) ?? [];
      return parsedTags.reduce((acc, t) => removeTagTerm(acc, t), q);
    });
  }, [cancelLoad, handleTagFilterChange]);

  const {
    selectedAudiobooks,
    setSelectedAudiobooks,
    crossPageFilter,
    setCrossPageFilter,
    selectedIds,
    effectiveSelectedIds,
    effectiveSelectedCount,
    hasSelection,
    allOnPageSelected,
    someOnPageSelected,
    selectedHasDeleted,
    selectedHasActive,
    selectedHasImport,
    showSelectAllBanner,
    handleToggleSelect,
    handleToggleSelectAllOnPage,
    handleClearSelection,
    handleSelectAllItems,
    dropSelectedIds,
  } = useLibrarySelection({
    audiobooks,
    totalCount,
    debouncedSearch,
    // Debounced too, deliberately: "select all matching" must mean the query
    // that produced the rows on screen, not one the user is still typing.
    parsedSearch: debouncedParsedSearch,
    filters,
    selectedTags,
    buildFieldFilters,
  });

  // Live row updates: core's books.book.changed.v1 carries one {kind, id} frame per
  // committed book write, and the batcher folds them into the 250 ms batches
  // applyBooksChanged takes, so the Library patches the affected rows in place instead
  // of reloading the page. Changes sent while the stream was down (a server restart, a
  // network blip) are lost, and the server may reset a subscriber that fell behind
  // (core.stream.reset.v1): on a resync do one same-query refresh, which keeps the
  // rows mounted and the scroll where it is (see useLibraryQuery). The refetch already
  // contains whatever the batcher still holds, so it drops that first: delivered after
  // the refetch, a created book would be counted twice in the "N new books" chip.
  const loadAudiobooksRef = useRef(loadAudiobooks);
  useEffect(() => {
    loadAudiobooksRef.current = loadAudiobooks;
  }, [loadAudiobooks]);
  const batches = useRef<BookChangeBatcher | null>(null);
  const updateRows = useRef({ applyBooksChanged, dropSelectedIds });
  useEffect(() => {
    updateRows.current = { applyBooksChanged, dropSelectedIds };
  });
  useEffect(() => {
    const batcher = createBookChangeBatcher((batch) => {
      void updateRows.current.applyBooksChanged(batch);
      if (batch.kind === 'deleted') updateRows.current.dropSelectedIds(batch.ids);
    });
    batches.current = batcher;
    return () => {
      batcher.dispose();
      batches.current = null;
    };
  }, []);
  useSessionEvents({
    topic: BOOK_CHANGED_TOPIC,
    onEvent(data) {
      const change = parseBookChange(data);
      if (change) batches.current?.add(change.kind, change.id);
      else console.warn('Invalid book change event');
    },
    onResync() {
      batches.current?.clear();
      clearLibraryCache();
      void loadAudiobooksRef.current();
    },
    onConnection(state) {
      const previous = streamStateRef.current;
      streamStateRef.current = state;
      if (state === previous) return;
      if (state === 'reconnecting') toast('Connection lost. Reconnecting...', 'warning');
      else if (previous === 'reconnecting') toast('Connection restored.', 'success');
    },
  });

  // Return the user to where they were after a reload or a trip to a book.
  useLibraryScrollKeeper({
    viewKey: searchParams.toString(),
    ready: !loading && audiobooks.length > 0,
  });

  const handleManualImport = () => {
    setImportFilePath('');
    setImportFilePaths([]);
    // THIS is the effective default, not the useState above: the dialog resets
    // its state every time it opens, so the initial value never survives. Both
    // are false so there is no path back to on. See the comment on the useState
    // declaration for why organizing on import is opt-in.
    setImportFileOrganize(false);
    setImportFileDialogOpen(true);
  };

  const handleOpenManualPathImport = () => {
    setManualImportPath('');
    setManualImportError(null);
    setManualImportOp(null);
    setManualImportDialogOpen(true);
  };

  const handleFolderImported = async (result: api.ImportFolderResult) => {
    const files = `${result.file_count} file${result.file_count === 1 ? '' : 's'}`;
    if (result.organize_skipped) {
      toast(
        `Imported "${result.title}" (${files}), but did not organize: ${result.organize_skipped}`,
        'warning'
      );
    } else {
      toast(`Imported "${result.title}" as one book (${files}).`, 'success');
    }
    clearLibraryCache();
    await loadAudiobooks();
  };

  const handleAddImportFilePath = () => {
    const trimmed = importFilePath.trim();
    if (!trimmed) return;
    setImportFilePaths((prev) => (prev.includes(trimmed) ? prev : [...prev, trimmed]));
    setImportFilePath('');
  };

  const handleToggleImportFilePath = (path: string) => {
    setImportFilePaths((prev) =>
      prev.includes(path) ? prev.filter((p) => p !== path) : [...prev, path]
    );
  };

  const handleRemoveImportFilePath = (path: string) => {
    setImportFilePaths((prev) => prev.filter((p) => p !== path));
  };

  const handleImportFile = async () => {
    const manualPath = importFilePath.trim();
    const targets = [...importFilePaths];
    if (manualPath && !targets.includes(manualPath)) {
      targets.push(manualPath);
    }

    if (targets.length === 0) {
      toast('Select one or more files to import from the server.', 'info');
      return;
    }

    setImportFileInProgress(true);
    try {
      const results = await Promise.allSettled(
        targets.map((path) => api.importFile(path, importFileOrganize))
      );
      const failures = results.filter((result) => result.status === 'rejected');

      // Surface a DECLINED organize. The server answers 201 with an
      // `organize_skipped` reason when it will not queue one (no root_dir, no
      // resolved author, registry unavailable, enqueue failed). Reporting only
      // rejected promises would show "Import started successfully." for an
      // import that imported fine and organized nothing -- the same silent
      // shape as the bug that made this flag worth wiring at all.
      const skipReasons = results
        .filter((r) => r.status === 'fulfilled')
        .map((r) => (r as PromiseFulfilledResult<api.ImportFileResult>).value?.organize_skipped)
        .filter((reason): reason is string => Boolean(reason));

      if (failures.length === 0 && skipReasons.length > 0) {
        // Distinct reasons, so N files failing the same gate read as one cause.
        const distinct = Array.from(new Set(skipReasons));
        toast(
          `Imported ${targets.length === 1 ? 'the file' : `${targets.length} files`}, but did not organize: ${distinct.join('; ')}`,
          'warning'
        );
      } else if (failures.length === 0) {
        toast(
          targets.length === 1
            ? 'Import started successfully.'
            : `Import started for ${targets.length} files.`,
          'success'
        );
      } else {
        const successCount = targets.length - failures.length;
        toast(
          failures.length === targets.length
            ? 'Failed to import selected files.'
            : `Imported ${successCount} of ${targets.length} files.`,
          'warning'
        );
      }
      setImportFileDialogOpen(false);
      setImportFilePath('');
      setImportFilePaths([]);
      clearLibraryCache();
      await loadAudiobooks();
    } catch (error) {
      console.error('Failed to import file:', error);
      const message = error instanceof Error ? error.message : 'Failed to import file.';
      toast(message, 'error');
    } finally {
      setImportFileInProgress(false);
    }
  };

  const startManualImportPolling = (operationId: string) => {
    if (manualImportPollCleanupRef.current) {
      manualImportPollCleanupRef.current();
    }

    let cleanedUp = false;
    let timeoutId: ReturnType<typeof setTimeout> | null = null;
    const terminalStatuses = [
      'completed',
      'failed',
      'canceled',
      'interrupted_dropped',
      'interrupted_restart',
    ];

    const poll = async () => {
      try {
        const op = await api.getOperationV2(operationId);
        if (cleanedUp) return;
        setManualImportOp(op);
        if (terminalStatuses.includes(op.status)) {
          setManualImportInProgress(false);
          manualImportPollCleanupRef.current = null;
          if (op.status === 'completed') {
            toast('Manual import completed.', 'success');
            setManualImportDialogOpen(false);
            setManualImportPath('');
            setManualImportError(null);
            clearLibraryCache();
            await loadAudiobooks();
          } else {
            const message = op.error_message || 'Manual import failed.';
            setManualImportError(message);
            toast(message, 'error');
          }
          return;
        }
        timeoutId = setTimeout(poll, 2000);
      } catch (error) {
        if (cleanedUp) return;
        const message = error instanceof Error ? error.message : 'Failed to poll manual import.';
        setManualImportInProgress(false);
        setManualImportError(message);
        toast(message, 'error');
        manualImportPollCleanupRef.current = null;
      }
    };

    timeoutId = setTimeout(poll, 2000);
    manualImportPollCleanupRef.current = () => {
      cleanedUp = true;
      if (timeoutId) {
        clearTimeout(timeoutId);
      }
    };
  };

  const handleManualPathImport = async () => {
    const path = manualImportPath.trim();
    if (!path) {
      setManualImportError('Enter an absolute path to import.');
      return;
    }

    setManualImportInProgress(true);
    setManualImportError(null);
    setManualImportOp(null);
    try {
      const { operation_id: operationId } = await api.startLibraryImport(path);
      if (!operationId) {
        throw new Error('Manual import did not return an operation ID.');
      }
      toast('Manual import started.', 'info');
      startManualImportPolling(operationId);
    } catch (error) {
      const message = error instanceof Error ? error.message : 'Failed to start manual import.';
      setManualImportInProgress(false);
      setManualImportError(message);
      toast(message, 'error');
    }
  };

  // Load audiobooks when filters change
  useEffect(() => {
    loadAudiobooks();
    // Load system status for library storage section
    (async () => {
      try {
        const status = await api.getSystemStatus();
        setSystemStatus(status);
      } catch (e) {
        console.error('Failed to load system status', e);
      }
    })();
  }, [loadAudiobooks]);

  // Refresh the soft-deleted panel, fetching the ROWS only if the panel is
  // currently open.
  //
  // Read through a ref rather than depending on `softDeletedExpanded` directly:
  // this callback is invoked from six mutation handlers (delete, batch delete,
  // restore, purge, …) and giving it a changing identity would re-fire the
  // mount effect below on every expand/collapse, re-issuing the fetch for no
  // reason. The ref is only ever read at call time, which is when the answer
  // matters.
  const softDeletedExpandedRef = useRef(softDeletedExpanded);
  useEffect(() => {
    softDeletedExpandedRef.current = softDeletedExpanded;
  }, [softDeletedExpanded]);
  const refreshSoftDeleted = useCallback(
    () => loadSoftDeleted(softDeletedExpandedRef.current),
    [loadSoftDeleted]
  );

  // On mount, fetch the COUNT only — the panel is collapsed, so its rows are
  // not rendered and pulling up to 10,000 of them was pure load-path cost. See
  // loadSoftDeleted in useLibraryQuery.ts for the measurements.
  useEffect(() => {
    refreshSoftDeleted();
  }, [refreshSoftDeleted]);

  // Opening the panel is what actually needs the rows.
  // The fetch is deliberately OUTSIDE the setState updater. React invokes
  // updaters twice under StrictMode, so a side effect in there would fire the
  // request twice on every open.
  const handleToggleSoftDeletedExpanded = useCallback(() => {
    const next = !softDeletedExpandedRef.current;
    setSoftDeletedExpanded(next);
    if (next) void loadSoftDeleted(true);
  }, [loadSoftDeleted]);

  // Watch the operations store: open the review dialog when a metadata fetch op completes.
  const activeOperations = useOperationsStore((state) => state.activeOperations);
  useEffect(() => {
    if (!pendingFetchOpId) return;
    const op = activeOperations.find((o) => o.id === pendingFetchOpId);
    if (!op) return;
    if (op.status !== 'completed' && op.status !== 'failed') return;

    // Forget the op before acting on it. The store rebuilds activeOperations
    // with Object.values() on every set, so the array identity changes on
    // every poll tick and this effect re-runs -- and nothing else here is
    // idempotent. Unfixed, a failed fetch re-toasts its error on every tick
    // forever, because the failure path never navigates away and so never
    // unmounts the page that is toasting. Clearing makes both outcomes fire
    // exactly once; the next run sees a null id and returns immediately.
    //
    // set-state-in-effect is suppressed rather than avoided. The obvious
    // alternative is a ref -- this id is never rendered, so it costs a render
    // it does not need. But writing state re-runs this effect immediately,
    // which is what catches an op that is already terminal by the time the
    // fetch call resolves; a ref would wait for the next poll tick, and if
    // none came the result would be dropped silently. An extra render is the
    // cheaper failure mode.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    setPendingFetchOpId(null);

    if (op.status === 'completed') {
      // The review surface is a screen now, not a modal over this page. The old
      // dialog took the whole viewport and ignored backdrop clicks and Escape,
      // so this was already a takeover; navigating is strictly less trapping,
      // and Library keeps its filters and page in the URL, so coming back
      // restores them.
      navigate(`${pagePaths.review}?lane=metadata`);
      toast('Metadata fetch complete — review results.', 'success');
    } else {
      toast('Metadata fetch failed.', 'error');
    }
  }, [activeOperations, navigate, pendingFetchOpId, toast]);

  const handleEdit = useCallback((audiobook: Audiobook) => {
    setEditingAudiobook(audiobook);
  }, []);

  const handleDelete = useCallback((audiobook: Audiobook) => {
    setBookPendingDelete(audiobook);
    setDeleteOptions({ softDelete: true, blockHash: false });
    setDeleteDialogOpen(true);
  }, []);

  const handleSaveMetadata = async (
    audiobook: Audiobook,
    _dirtyFields: Set<string>,
    lockChanges: Record<string, boolean>
  ) => {
    try {
      // The padlocks in the dialog only travel as lock-only overrides here:
      // this payload is the whole form object and (separately) does not
      // auto-lock edited fields, so dirty fields are deliberately not sent.
      const overrides = buildOverrides(audiobook, new Set(), lockChanges);
      const payload = Object.keys(overrides).length > 0 ? { ...audiobook, overrides } : audiobook;
      const { book: saved, warnings } = api.splitUpdateWarnings(
        await api.updateBook(audiobook.id, payload)
      );
      // Update local state with server response
      setAudiobooks((prev) => prev.map((ab) => (ab.id === audiobook.id ? saved : ab)));
      setEditingAudiobook(null);
      if (warnings.length > 0) {
        toast(`Metadata saved, but not completely: ${warnings.join('; ')}`, 'warning');
      } else {
        toast('Metadata saved.', 'success');
      }
    } catch (error) {
      console.error('Failed to save audiobook:', error);
      toast('Failed to save metadata. Please try again.', 'error');
    }
  };

  const handleConfirmDelete = async () => {
    if (!bookPendingDelete) return;
    setDeleteInProgress(true);
    try {
      const result = await api.deleteBook(bookPendingDelete.id, {
        softDelete: deleteOptions.softDelete,
        blockHash: deleteOptions.blockHash,
      });
      const baseMessage = deleteOptions.softDelete
        ? 'Audiobook was soft deleted and hidden from the library.'
        : 'Audiobook was deleted.';
      const { notice, severity } = describeBlockOutcome(deleteOptions.blockHash, result);
      toast(`${baseMessage}${notice}`, severity);
      // The deleted book must leave the selection: it is persisted, and a
      // trashed row left in it was offered to Link as Versions.
      const deletedId = bookPendingDelete.id;
      setSelectedAudiobooks((prev) => prev.filter((b) => b.id !== deletedId));
      setDeleteDialogOpen(false);
      setBookPendingDelete(null);
      clearLibraryCache();
      await loadAudiobooks();
      await refreshSoftDeleted();
    } catch (error) {
      console.error('Failed to delete audiobook:', error);
      toast(
        describeDeleteBookError(error, 'Failed to delete audiobook. Please try again.'),
        'error'
      );
    } finally {
      setDeleteInProgress(false);
    }
  };

  const handleCloseDeleteDialog = () => {
    setDeleteDialogOpen(false);
    setBookPendingDelete(null);
  };

  const handleBatchDelete = async () => {
    if (!hasSelection) return;
    // Cross-page filter delete is not yet supported — it would require iterating
    // potentially 60K+ books per-ID. Ask the user to narrow the selection.
    if (crossPageFilter !== null) {
      toast(
        'Cross-page delete is not yet supported. Narrow your selection to the current page first.',
        'info'
      );
      setBatchDeleteDialogOpen(false);
      return;
    }
    setBatchDeleteInProgress(true);
    try {
      const activeBooks = selectedAudiobooks.filter((book) => !book.marked_for_deletion);
      const idsToDelete = activeBooks.map((b) => b.id);
      // No hash blocking in bulk: the selection is often a set of duplicates
      // that share one file, and blocking that hash hides the copy that stays.
      await Promise.all(
        idsToDelete.map((id) => api.deleteBook(id, { softDelete: true, blockHash: false }))
      );
      toast(`Soft deleted ${activeBooks.length} selected audiobooks.`, 'success');
      setCrossPageFilter(null);
      setSelectedAudiobooks([]);
      clearLibraryCache();
      await loadAudiobooks();
      await refreshSoftDeleted();
    } catch (error) {
      console.error('Failed to batch delete audiobooks:', error);
      toast(
        describePermissionDenied(error, 'move books to the trash') ??
          'Failed to delete selected audiobooks.',
        'error'
      );
    } finally {
      setBatchDeleteInProgress(false);
      setBatchDeleteDialogOpen(false);
    }
  };

  const handleBatchRestore = async () => {
    if (!hasSelection) return;
    setBatchRestoreInProgress(true);
    try {
      const deletedBooks = selectedAudiobooks.filter((book) => book.marked_for_deletion);
      await Promise.all(deletedBooks.map((book) => api.restoreSoftDeletedBook(book.id)));
      toast(`Restored ${deletedBooks.length} selected audiobooks.`, 'success');
      setSelectedAudiobooks([]);
      setCrossPageFilter(null);
      clearLibraryCache();
      await loadAudiobooks();
      await refreshSoftDeleted();
    } catch (error) {
      console.error('Failed to restore selected audiobooks:', error);
      toast(
        describePermissionDenied(error, 'restore books from the trash') ??
          'Failed to restore selected audiobooks.',
        'error'
      );
    } finally {
      setBatchRestoreInProgress(false);
    }
  };

  // The books a merge or combine is working on in the background. Their
  // buttons stay disabled until the operation ends, so the same books cannot be
  // submitted twice. The tracker is app-level: it follows the operation, toasts
  // its outcome and keeps these ids across navigation and a reload; this page
  // only reacts to an end (below).
  const bookOps = useOperationTracker();
  const selectedIdsForBookOps = useMemo(
    () => selectedAudiobooks.map((b) => b.id),
    [selectedAudiobooks]
  );
  const bookOpBlockedReason = bookOps.anyPending(selectedIdsForBookOps)
    ? BOOK_OP_PENDING_REASON
    : null;

  // The toast action that opens a background operation in the Activity view.
  const viewOperationAction = (operationId: string) => ({
    label: 'View operation',
    onClick: () => navigate(activityOpPath(operationId)),
  });

  // What to reload once a background merge or combine ended. A ref, so an
  // operation that outlives many renders refreshes with the current filters
  // and page, not the ones from when it started.
  const refreshAfterBookOpRef = useRef<() => Promise<void>>(async () => {});
  useEffect(() => {
    refreshAfterBookOpRef.current = async () => {
      clearLibraryCache();
      await loadAudiobooks();
    };
  });

  // Drops the finished operation's books from the selection (the user may
  // have picked others meanwhile) and its cross-page selection.
  const clearSelectionOf = (ids: readonly string[]) => {
    const gone = new Set(ids);
    setSelectedAudiobooks((prev) => prev.filter((b) => !gone.has(b.id)));
    setCrossPageFilter(null);
  };

  // A merge or combine ended (or a combine was undone) while this page is
  // showing: drop its books from the selection when it changed them, and reload.
  // The tracker already toasted the outcome; it does so even when this page is
  // not mounted (then there is nothing here to refresh: the next visit loads).
  const onBookOpEndRef = useRef<(end: TrackedOpEnd) => void>(() => {});
  useEffect(() => {
    onBookOpEndRef.current = (end) => {
      if (end.kind === 'purge') return;
      if (end.kind === 'merge' && end.status === 'completed') {
        clearSelectionOf(end.descriptor.bookIds);
      }
      if (end.kind === 'combine') {
        const r = end.result as { failed?: boolean } | null;
        // A refused combine changed nothing, so the selection stays for a
        // retry; anything else (including a part-way stop) changed rows.
        if (end.status === 'completed' && !r?.failed) clearSelectionOf(end.descriptor.bookIds);
      }
      void refreshAfterBookOpRef.current();
    };
  });
  const { subscribe: subscribeToOps } = bookOps;
  useEffect(() => subscribeToOps((end) => onBookOpEndRef.current(end)), [subscribeToOps]);

  // Every book stays in the library as a version of the main one. (POST
  // /audiobooks/link, which this used to call, moves the others to the trash.)
  const handleLinkAsVersions = async () => {
    // A trashed book cannot be linked. Drop them here so the request is what the
    // dialog showed.
    const candidates = selectedAudiobooks.filter((b) => !b.marked_for_deletion);
    if (candidates.length < 2) {
      toast(
        'Linking needs at least two books that are not in the trash. The selection has fewer.',
        'error'
      );
      return;
    }
    if (bookOps.anyPending(candidates.map((b) => b.id))) {
      toast(BOOK_OP_PENDING_REASON, 'warning');
      return;
    }
    setMergeInProgress(true);
    const main = candidates.find((b) => b.id === mergePrimaryId) ?? candidates[0];
    const others = candidates.filter((b) => b.id !== main.id);
    let linked = 0;
    try {
      for (const other of others) {
        await api.linkBookVersion(main.id, other.id);
        linked++;
      }
      await api.setPrimaryVersion(main.id);
      setMergeDialogOpen(false);
      clearSelectionOf(candidates.map((b) => b.id));
      toast(
        `Linked ${candidates.length} books as versions. "${main.title}" is the listed one.`,
        'success'
      );
    } catch (error) {
      console.error('Failed to link books as versions:', error);
      const reason = describeDeleteBookError(error, 'The server did not answer.');
      const done =
        linked === 0
          ? 'Nothing was linked.'
          : linked < others.length
            ? `Linked ${linked} of ${others.length}, then stopped.`
            : 'The books are linked, but the main one could not be set.';
      toast(`${done} ${reason}`, 'error');
    } finally {
      setMergeInProgress(false);
      if (linked > 0) void refreshAfterBookOpRef.current();
    }
  };

  // handleCombineIntoOneBook combines the selected single-file books into ONE
  // multi-file book on the chosen survivor (mergePrimaryId), hard-deleting the
  // absorbed shells (soft-deleted, undoable). Distinct from handleLinkAsVersions
  // (version-group merge). The combine runs as a background operation: this
  // handler returns once the server has queued it.
  const handleCombineIntoOneBook = async () => {
    if (selectedAudiobooks.length < 2) return;
    if (bookOps.anyPending(selectedAudiobooks.map((b) => b.id))) {
      toast(BOOK_OP_PENDING_REASON, 'warning');
      return;
    }
    setCombineInProgress(true);
    try {
      const keepId = mergePrimaryId || selectedAudiobooks[0].id;
      const mergeIds = selectedAudiobooks.filter((b) => b.id !== keepId).map((b) => b.id);
      const override =
        combineOverrideTitle || combineOverrideAuthor || combineOverrideNarrator
          ? {
              title: combineOverrideTitle || undefined,
              author: combineOverrideAuthor || undefined,
              narrator: combineOverrideNarrator || undefined,
            }
          : undefined;
      const started = await api.combineBooks(keepId, mergeIds, override);
      setCombineOverrideTitle('');
      setCombineOverrideAuthor('');
      setCombineOverrideNarrator('');
      setCombineDialogOpen(false);
      toast(
        'Combine started - running in the background.',
        'info',
        viewOperationAction(started.id)
      );
      bookOps.track({ operationId: started.id, kind: 'combine', bookIds: [keepId, ...mergeIds] });
    } catch (error) {
      // Refused before it was queued (400, 404, or 409 for a trashed or
      // protected book): the reason is in the message, and the dialog
      // stays open so the selection can be fixed.
      console.error('Failed to combine books:', error);
      toast(describeCombineFailure(error).message, 'error');
    } finally {
      setCombineInProgress(false);
    }
  };

  // "Purge now" runs the nightly purge's path for this book: listening
  // progress moves to the copy Audiobookshelf lists first; with no such copy
  // the server refuses (HAS_PROGRESS) and the discard confirmation opens.
  const handlePurgeOne = async (book: Audiobook) => {
    setPurgingBookId(book.id);
    try {
      const result = await api.deleteBook(book.id, { softDelete: false, blockHash: false });
      const moved = result.progress_moved
        ? ' Its listening progress was moved to the copy in the library.'
        : '';
      const warn = result.warnings?.length ? ` (${result.warnings.join('; ')})` : '';
      toast(
        `"${book.title}" was purged from the library.${moved}${warn}`,
        result.warnings?.length ? 'warning' : 'success'
      );
      clearLibraryCache();
      await loadAudiobooks();
      await refreshSoftDeleted();
    } catch (error) {
      console.error('Failed to purge audiobook', error);
      if (isHasProgressRefusal(error)) {
        toast(describeDeleteBookError(error, 'This book has listening progress.'), 'warning');
        setDiscardPrompt(book);
        await refreshSoftDeleted();
      } else {
        toast(
          describeDeleteBookError(error, 'Failed to purge audiobook.', { inTrash: true }),
          'error'
        );
      }
    } finally {
      setPurgingBookId(null);
    }
  };

  // "Discard progress and purge" for a trashed book the nightly purge keeps
  // because a user has listening progress on it. The section's confirm
  // dialog has already been accepted when this runs.
  const handleDiscardProgressOne = async (book: Audiobook) => {
    setDiscardingBookId(book.id);
    try {
      const result = await api.discardProgressAndPurge(book.id);
      const warn = result.warnings?.length ? ` (${result.warnings.join('; ')})` : '';
      toast(
        `"${book.title}" was purged and its listening progress discarded.${warn}`,
        result.warnings?.length ? 'warning' : 'success'
      );
      clearLibraryCache();
      await loadAudiobooks();
      await refreshSoftDeleted();
    } catch (error) {
      console.error('Failed to discard progress and purge', error);
      toast(
        describeDeleteBookError(error, 'Failed to discard progress and purge.', { inTrash: true }),
        'error'
      );
      if (isProgressDiscardedBookKeptRefusal(error)) {
        // The progress is gone though the book stayed: its row in the trash
        // list must stop offering the discard.
        await refreshSoftDeleted();
      }
    } finally {
      setDiscardingBookId(null);
    }
  };

  const handleRestoreOne = async (book: Audiobook) => {
    setRestoringBookId(book.id);
    try {
      await api.restoreSoftDeletedBook(book.id);
      toast(`"${book.title}" was restored to the library.`, 'success');
      clearLibraryCache();
      await loadAudiobooks();
      await refreshSoftDeleted();
    } catch (error) {
      console.error('Failed to restore audiobook', error);
      // A 409 MERGE_BUSY says a merge or combine is running; show the server's text.
      toast(describeDeleteBookError(error, 'Failed to restore audiobook.'), 'error');
    } finally {
      setRestoringBookId(null);
    }
  };

  // The purge dialog runs the preview and the purge itself; this is its
  // "a purge ended" hook: say what it did and reload what it changed.
  // The run lives here, not in the dialog: it keeps polling, keeps the row
  // actions disabled (purgeInProgress) and fires this handler even when the
  // dialog was closed mid-run.
  // The operation tracker toasts the outcome of a queued purge (even after a
  // navigation or reload); this page only reloads what it changed. A purge the
  // server refused before queueing has no operation, so no tracker toast: say
  // it here, once (the dialog says it when it is open).
  const handlePurgeFinished = async (end: PurgeRunEnd) => {
    if (!end.result && !end.operationId && !purgeDialogOpenRef.current) {
      toast(end.error, 'error');
    }
    clearLibraryCache();
    await loadAudiobooks();
    await refreshSoftDeleted();
  };
  const handlePurgeStarted = (operationId: string) =>
    toast('Purge started - running in the background.', 'info', viewOperationAction(operationId));
  const purgeRun = usePurgeRun(
    handlePurgeFinished,
    handlePurgeStarted,
    () => purgeDialogOpenRef.current
  );
  const purgeInProgress = purgeRun.running;

  const handleBatchSave = async (updates: Partial<Audiobook>) => {
    try {
      // Use the single-call batch API instead of N individual
      // PUT requests. One round trip, one DB write loop. The
      // old path did Promise.allSettled(N × updateBook) which
      // was both slower and noisier in the activity log.
      const result = await api.batchUpdateBooks(
        effectiveSelectedIds,
        updates as Record<string, unknown>
      );
      if (result.failed > 0) {
        toast(`Updated ${result.updated} audiobooks, ${result.failed} failed.`, 'warning');
      } else {
        toast(`Updated metadata for ${result.updated} audiobooks.`, 'success');
      }
      clearLibraryCache();
      loadAudiobooks();
      setSelectedAudiobooks([]);
      setCrossPageFilter(null);
      setBatchEditOpen(false);
    } catch (error) {
      console.error('Failed to batch update audiobooks:', error);
      toast(
        describePermissionDenied(error, 'make this change to the selected audiobooks') ??
          'Failed to update audiobooks. Please try again.',
        'error'
      );
    }
  };

  const handleClick = useCallback(
    (audiobook: Audiobook) => {
      // Save current library URL so BookDetail can return here directly
      sessionStorage.setItem(
        'library_return_url',
        window.location.pathname + window.location.search
      );
      navigate(bookPath(audiobook.id));
    },
    [navigate]
  );

  const handleVersionManage = (audiobook: Audiobook) => {
    setVersionManagingAudiobook(audiobook);
    setVersionManagementOpen(true);
  };

  const handleVersionManagementClose = () => {
    setVersionManagementOpen(false);
    setVersionManagingAudiobook(null);
  };

  const handleVersionUpdate = () => {
    clearLibraryCache();
    loadAudiobooks();
  };

  const handleFetchMetadata = async (audiobook: Audiobook) => {
    try {
      const result = await api.fetchBookMetadata(audiobook.id);
      if (result?.queued || result?.review_only) toast(result.message, 'info');
      // Reload audiobooks to show updated data
      clearLibraryCache();
      loadAudiobooks();
    } catch (error) {
      console.error('Failed to fetch metadata:', error);
      toast('Failed to fetch metadata. Please try again.', 'error');
    }
  };

  const handleBulkWriteBack = async () => {
    const ids = effectiveSelectedIds.filter((id) => {
      // When cross-page selection is active, we can't filter by marked_for_deletion.
      // Pass all selected IDs; the backend skips deleted books gracefully.
      if (crossPageFilter !== null) return true;
      const book = selectedAudiobooks.find((b) => b.id === id);
      return book ? !book.marked_for_deletion : true;
    });
    if (ids.length === 0) {
      toast('Select active audiobooks to save to files.', 'info');
      return;
    }

    setBulkWriteBackInProgress(true);
    try {
      const result = await withOptimisticOperation('batch_save_to_files', () =>
        api.batchWriteBackMetadata(ids, bulkWriteBackRename && canOrganize, bulkWriteBackForce)
      );
      toast(`Saving ${ids.length} books to files…`, 'success');
      void result;
      setBulkWriteBackDialogOpen(false);
      setCrossPageFilter(null);
      setSelectedAudiobooks([]);
    } catch (error) {
      console.error('Failed to start save to files:', error);
      toast('Failed to start save to files.', 'error');
    } finally {
      setBulkWriteBackInProgress(false);
    }
  };

  const handleCloseBulkWriteBackDialog = () => {
    if (bulkWriteBackInProgress) {
      return;
    }
    setBulkWriteBackDialogOpen(false);
    setBulkWriteBackResult(null);
    setBulkWriteBackRename(false);
  };

  const handleBulkSaveAll = async () => {
    setBulkSaveAllStarting(true);
    try {
      const result = await api.bulkWriteBackMetadata({ rename: bulkSaveAllRename && canOrganize });
      if (result.operation_id) {
        toast(
          `Bulk save started for ${result.estimated_books} books. Check Activity for progress.`,
          'success'
        );
        setBulkSaveAllDialogOpen(false);
      } else {
        toast(result.message || 'No books matched the filters.', 'info');
      }
    } catch (error) {
      console.error('Failed to start bulk write-back:', error);
      toast('Failed to start bulk save operation.', 'error');
    } finally {
      setBulkSaveAllStarting(false);
    }
  };

  const handleCloseBulkSaveAllDialog = () => {
    if (bulkSaveAllStarting) return;
    setBulkSaveAllDialogOpen(false);
  };

  const requestDuplicateAction = (
    duplicate: Audiobook,
    existing: Audiobook
  ): Promise<DuplicateAction> =>
    new Promise((resolve) => {
      duplicateResolverRef.current = resolve;
      setDuplicateDialog({ duplicate, existing });
    });

  const handleDuplicateAction = (action: DuplicateAction) => {
    if (duplicateResolverRef.current) {
      duplicateResolverRef.current(action);
      duplicateResolverRef.current = null;
    }
    setDuplicateDialog(null);
  };

  const handleBulkOrganize = async () => {
    if (!hasSelection) {
      toast('Select audiobooks to organize.', 'info');
      return;
    }

    const importBooks = selectedAudiobooks.filter((book) => book.library_state === 'imported');
    if (importBooks.length === 0) {
      toast('Select import-state audiobooks to organize.', 'info');
      return;
    }
    const importBookIds = importBooks.map((book) => book.id);

    setBulkOrganizeInProgress(true);
    setBulkOrganizeError(null);
    bulkOrganizeCancelRef.current = false;
    const snapshot = new Map<string, Audiobook>();
    importBooks.forEach((book) => {
      snapshot.set(book.id, { ...book });
    });
    bulkOrganizeSnapshotRef.current = snapshot;

    const total = importBooks.length;
    const results: BulkActionResult[] = [];
    let completed = 0;
    let encounteredError = false;
    setBulkOrganizeProgress({ total, completed, results: [] });

    const organizedByHash = new Map<string, Audiobook>();
    audiobooks
      .filter((item) => item.library_state === 'organized')
      .forEach((item) => {
        buildHashCandidates(item).forEach((hash) => {
          organizedByHash.set(hash, item);
        });
      });

    const findDuplicate = (target: Audiobook): Audiobook | null => {
      for (const hash of buildHashCandidates(target)) {
        const match = organizedByHash.get(hash);
        if (match && match.id !== target.id) {
          return match;
        }
      }
      return null;
    };

    try {
      await api.startOrganize(undefined, undefined, importBookIds);

      for (const book of importBooks) {
        if (bulkOrganizeCancelRef.current) {
          break;
        }
        const organizeError = book.organize_error;
        if (organizeError) {
          const errorMessage = `Failed to organize ${book.title || 'audiobook'}.`;
          results.push({
            book_id: book.id,
            title: book.title,
            status: 'error',
            message: organizeError,
          });
          completed += 1;
          setBulkOrganizeProgress({
            total,
            completed,
            results: [...results],
          });
          setBulkOrganizeError({
            book,
            message: errorMessage,
          });
          encounteredError = true;
          break;
        }

        const duplicate = findDuplicate(book);
        if (duplicate) {
          const action = await requestDuplicateAction(book, duplicate);
          if (action === 'skip') {
            results.push({
              book_id: book.id,
              title: book.title,
              status: 'skipped',
              message: 'Skipped duplicate file.',
            });
            completed += 1;
            setBulkOrganizeProgress({
              total,
              completed,
              results: [...results],
            });
            continue;
          }
          if (action === 'link') {
            const groupId = duplicate.version_group_id || `group-${duplicate.id}`;
            await api.linkBookVersion(duplicate.id, book.id);
            setAudiobooks((prev) =>
              prev.map((item) => {
                if (item.id === duplicate.id) {
                  return {
                    ...item,
                    version_group_id: groupId,
                    is_primary_version: true,
                  };
                }
                if (item.id === book.id) {
                  return { ...item, version_group_id: groupId };
                }
                return item;
              })
            );
          }
          if (action === 'replace') {
            setAudiobooks((prev) =>
              prev.map((item) =>
                item.id === duplicate.id ? { ...item, marked_for_deletion: true } : item
              )
            );
          }
        }

        results.push({
          book_id: book.id,
          title: book.title,
          status: 'organized',
        });
        setAudiobooks((prev) =>
          prev.map((ab) => (ab.id === book.id ? { ...ab, library_state: 'organized' } : ab))
        );
        buildHashCandidates(book).forEach((hash) => {
          organizedByHash.set(hash, book);
        });
        completed += 1;
        setBulkOrganizeProgress({ total, completed, results: [...results] });
      }

      if (bulkOrganizeCancelRef.current) {
        toast('Organize cancelled.', 'info');
      } else if (!encounteredError) {
        toast(`Successfully organized ${completed} audiobooks.`, 'success');
        setSelectedAudiobooks([]);
        setCrossPageFilter(null);
      }

      if (!bulkOrganizeCancelRef.current && !encounteredError) {
        clearLibraryCache();
        await loadAudiobooks();
      }
    } catch (error) {
      console.error('Failed to organize selected audiobooks:', error);
      toast('Failed to organize selected audiobooks.', 'error');
    } finally {
      setBulkOrganizeInProgress(false);
      bulkOrganizeCancelRef.current = false;
    }
  };

  const handleCancelBulkOrganize = () => {
    if (!bulkOrganizeInProgress) {
      setBulkOrganizeDialogOpen(false);
      setBulkOrganizeProgress(null);
      setBulkOrganizeError(null);
      return;
    }
    bulkOrganizeCancelRef.current = true;
  };

  const handleCloseOrganizeError = () => {
    setBulkOrganizeError(null);
  };

  const handleOrganizeRollback = async () => {
    const snapshot = bulkOrganizeSnapshotRef.current;
    if (!snapshot.size) {
      setBulkOrganizeError(null);
      return;
    }

    // runOrganizeRollback never throws: it stops at the first failed book
    // and reports how many were restored before it, with every warning so
    // far. Books before a failure did change, so the cache is cleared and the
    // list reloaded either way.
    const result = await runOrganizeRollback([...snapshot.values()]);
    if (result.failed) {
      console.error('Failed to rollback organize:', result.failed);
    } else {
      setBulkOrganizeError(null);
    }
    toast(result.message, result.severity);
    clearLibraryCache();
    try {
      await loadAudiobooks();
    } catch (error) {
      console.error('Failed to reload the library after a rollback:', error);
    }
  };

  const handleParseWithAI = async (audiobook: Audiobook) => {
    try {
      await api.parseAudiobookWithAI(audiobook.id);
      // Reload audiobooks to show updated data
      clearLibraryCache();
      loadAudiobooks();
    } catch (error) {
      console.error('Failed to parse with AI:', error);
      toast('Failed to parse with AI. Please try again.', 'error');
    }
  };

  const handleFiltersChange = baseHandleFiltersChange;

  const handleSortChange = (newSort: SortField) => {
    setSortChoice(newSort);
    if (newSort === SortField.CreatedAt || newSort === SortField.AddedAt) {
      setSortOrder(SortOrder.Descending);
    }
  };

  const handleColumnSortChange = (sortKey: string, order: 'asc' | 'desc') => {
    setSortChoice(sortKey as SortField);
    setSortOrder(order === 'asc' ? SortOrder.Ascending : SortOrder.Descending);
  };

  const libraryBookCount =
    systemStatus?.library_book_count ?? systemStatus?.library.book_count ?? 0;
  const importBookCount =
    systemStatus?.import_book_count ?? systemStatus?.import_paths?.book_count ?? 0;
  const librarySizeBytes =
    systemStatus?.library_size_bytes ?? systemStatus?.library.total_size ?? 0;
  const importSizeBytes =
    systemStatus?.import_size_bytes ?? systemStatus?.import_paths?.total_size ?? 0;

  // Import path management handlers
  const handleAddImportPath = async () => {
    if (!newImportPath.trim()) return;

    try {
      const detailed = await api.addImportPathDetailed(
        newImportPath,
        newImportPath.split('/').pop() || 'Library'
      );
      const importPath = detailed.importPath;
      const newPath: ImportPath = {
        id: importPath.id,
        path: importPath.path,
        status: detailed.scan_operation_id ? 'scanning' : 'idle',
        book_count: importPath.book_count,
      };
      setImportPaths((prev) => [...prev, newPath]);
      setNewImportPath('');
      setShowServerBrowser(false);
      setAddPathDialogOpen(false);

      // If scan started, poll status until complete then refresh folders
      if (detailed.scan_operation_id) {
        const opId = detailed.scan_operation_id;
        const pollInterval = 2000;
        let attempts = 0;
        const maxAttempts = 150; // ~5 minutes
        const pollTimerRef: { current: NodeJS.Timeout | null } = { current: null };
        const isUnmountedPollRef = { current: false };

        const poll = async () => {
          if (isUnmountedPollRef.current) return;
          try {
            const op = await api.getOperationStatus(opId);
            if (isUnmountedPollRef.current) return;
            if (op.status === 'completed' || op.status === 'failed' || op.status === 'canceled') {
              // Refresh folder list to get updated book counts
              const folders = await api.getImportPaths();
              if (!isUnmountedPollRef.current) {
                setImportPaths(
                  folders.map((f) => ({
                    id: f.id,
                    path: f.path,
                    status: 'idle',
                    book_count: f.book_count,
                  }))
                );
              }
              return; // stop polling
            }
            attempts++;
            if (attempts < maxAttempts && !isUnmountedPollRef.current) {
              pollTimerRef.current = setTimeout(poll, pollInterval);
            }
          } catch (_e) {
            if (isUnmountedPollRef.current) return;
            attempts++;
            if (attempts < maxAttempts) {
              pollTimerRef.current = setTimeout(poll, pollInterval);
            }
          }
        };
        pollTimerRef.current = setTimeout(poll, pollInterval);
      }
    } catch (error) {
      if (addPathGate.refuse(error)) return;
      console.error('Failed to add import path:', error);
    }
  };

  const handleServerBrowserSelect = (path: string, isDir: boolean) => {
    if (isDir) {
      setNewImportPath(path);
    }
  };

  const handleRemoveImportPath = async (id: number) => {
    setRemovingPathId(id.toString());
    try {
      await api.removeImportPath(id);
      setImportPaths((prev) => prev.filter((p) => p.id !== id));
    } catch (error) {
      console.error('Failed to remove import path:', error);
    } finally {
      setRemovingPathId(null);
    }
  };

  const startPolling = (opId: string, type: 'scan' | 'organize') => {
    const cleanup = pollOperation(
      opId,
      { intervalMs: 2000 },
      (op) => {
        if (type === 'scan') setActiveScanOp(op);
        else setActiveOrganizeOp(op);
      },
      async (op) => {
        if (type === 'scan') {
          const folders = await api.getImportPaths();
          setImportPaths(
            folders.map((f) => ({
              id: f.id,
              path: f.path,
              status: 'idle',
              book_count: f.book_count,
            }))
          );
          setActiveScanOp(op);
        } else {
          setOrganizeRunning(false);
          setActiveOrganizeOp(op);
        }
        clearLibraryCache();
        loadAudiobooks();
        pollingCleanupRef.current = null; // Clear when operation completes
      },
      (err) => {
        console.warn('Polling error', err);
        if (type === 'organize') setOrganizeRunning(false);
        pollingCleanupRef.current = null; // Clear on error
      }
    );
    // Store cleanup function so it can be called on unmount
    pollingCleanupRef.current = cleanup;
  };

  const handleScanImportPath = async (id: number) => {
    setScanningPathId(id.toString());
    try {
      const pathEntry = importPaths.find((p) => p.id === id);
      const path = pathEntry?.path;
      if (!path) return;
      setImportPaths((prev) => prev.map((p) => (p.id === id ? { ...p, status: 'scanning' } : p)));
      const op = await api.startScan(path);
      startPolling(op.id, 'scan');
    } catch (error) {
      console.error('Failed to scan import path:', error);
      setImportPaths((prev) => prev.map((p) => (p.id === id ? { ...p, status: 'idle' } : p)));
      setScanningPathId(null);
    }
  };

  const handleScanAll = async () => {
    setScanningAll(true);
    try {
      // Mark all paths scanning
      setImportPaths((prev) => prev.map((p) => ({ ...p, status: 'scanning' })));
      const op = await api.startScan(); // no folder path -> scan all
      startPolling(op.id, 'scan');
    } catch (error) {
      console.error('Failed to start full scan:', error);
      setImportPaths((prev) => prev.map((p) => ({ ...p, status: 'idle' })));
      setScanningAll(false);
    }
  };

  const handleFullRescan = async () => {
    try {
      // Mark all paths scanning
      setImportPaths((prev) => prev.map((p) => ({ ...p, status: 'scanning' })));
      // Force full rescan with database path updates
      const op = await api.startScan(undefined, undefined, true);
      startPolling(op.id, 'scan');
    } catch (error) {
      console.error('Failed to start full rescan:', error);
      setImportPaths((prev) => prev.map((p) => ({ ...p, status: 'idle' })));
    }
  };

  // Adds the organized library root to the scan WITHOUT re-hashing every file
  // in the library the way Full Rescan (force_update) does -- unchanged files
  // are still skipped. This is the option to reach for "find new books
  // anywhere in the library", not Full Rescan.
  const handleScanEverything = async () => {
    try {
      setImportPaths((prev) => prev.map((p) => ({ ...p, status: 'scanning' })));
      const op = await api.startScan(undefined, undefined, false, true);
      startPolling(op.id, 'scan');
    } catch (error) {
      console.error('Failed to start whole-library scan:', error);
      setImportPaths((prev) => prev.map((p) => ({ ...p, status: 'idle' })));
    }
  };

  const handleFingerprintRescanFull = async () => {
    if (!window.confirm('Re-fingerprint ALL files? This may take a while for large libraries.')) {
      return;
    }
    try {
      const op = await api.triggerFingerprintBackfill('all');
      toast(`Fingerprint rescan started. Operation ID: ${op.id}`, 'success');
    } catch (error) {
      console.error('Failed to trigger fingerprint rescan:', error);
      toast('Failed to start fingerprint rescan', 'error');
    }
  };

  const handleFingerprintRescanMissing = async () => {
    try {
      const op = await api.triggerFingerprintBackfill('missing');
      toast(`Fingerprint rescan started. Operation ID: ${op.id}`, 'success');
    } catch (error) {
      console.error('Failed to trigger fingerprint rescan:', error);
      toast('Failed to start fingerprint rescan', 'error');
    }
  };

  const handleOrganizeLibrary = async () => {
    try {
      setOrganizeRunning(true);
      const op = await api.startOrganize();
      startPolling(op.id, 'organize');
    } catch (e) {
      console.error('Failed to start organize', e);
      setOrganizeRunning(false);
    }
  };

  const handleFetchReview = async () => {
    try {
      const ids = effectiveSelectedIds;
      const resp = await withOptimisticOperation('metadata_candidate_fetch', () =>
        api.batchFetchCandidates({ book_ids: ids })
      );
      const opId = resp.operation_id;
      if (!opId) {
        toast('All selected books are already being fetched.', 'info');
        return;
      }
      setPendingFetchOpId(opId);
      toast(
        `Metadata fetch started for ${ids.length} book${ids.length !== 1 ? 's' : ''}. Click Review when complete to open candidates.`,
        'info'
      );
    } catch {
      toast('Failed to start metadata fetch', 'error');
    }
  };

  const handleFetchAllUnmatched = async () => {
    try {
      // Insert the bell placeholder BEFORE the round-trip — server-side
      // selection of "all unmatched" is slow on big libraries and the
      // user previously got zero feedback while it ran.
      const resp = await withOptimisticOperation('metadata_candidate_fetch', () =>
        api.batchFetchCandidates({ selection: { filter: { only_unmatched: true } } })
      );
      if (!resp.operation_id) {
        toast(resp.message ?? 'All books already have matched candidates.', 'info');
        return;
      }
      toast(
        `Fetching metadata for ${resp.book_count ?? 'unmatched'} books — check the operations list for progress.`,
        'info'
      );
    } catch {
      toast('Failed to start unmatched fetch', 'error');
    }
  };

  const handleResumeReview = async () => {
    try {
      // limit=1, and read `total` rather than entries.length. This handler needs
      // exactly two things — is the pending set empty, and how big is it — and
      // both come from `total`, which the server computes over the whole
      // filtered set regardless of limit. Sending no limit meant limit=0, which
      // the endpoint reads as "return every row": 40,485 rows / 7.35 MB parsed
      // in the browser on a button click, every field then thrown away.
      //
      // ReviewWorkspace pages its own data, so nothing downstream of this
      // navigate() consumes the rows either.
      const cached = await api.listCachedCandidates('pending', 1);
      if (cached.total === 0) {
        toast(
          'No books with pending metadata candidates found. Click Fetch Selected to populate the cache.',
          'info'
        );
        return;
      }
      navigate(`${pagePaths.review}?lane=metadata`);
      toast(`${cached.total} book${cached.total === 1 ? '' : 's'} ready for review.`, 'info');
    } catch {
      toast('Failed to load pending review', 'error');
    }
  };

  // Right-clicking one of several selected books acts on all of them. With one
  // selected, the book's own menu says more.
  const selectionMenu = useContextMenu<null>();
  const [visibilityAt, setVisibilityAt] = useState<ContextMenuPosition | null>(null);
  const audienceProps = {
    bookIds: selectedIdsForBookOps,
    onChanged: () => void loadAudiobooksRef.current(),
  };

  // What the floating bar and the right-click menu both offer for the selection.
  const selectionActions: SelectionActionsInput = {
    selectedCount: selectedAudiobooks.length,
    onBatchEditClick: () => setBatchEditOpen(true),
    onFetchReviewClick: () => void handleFetchReview(),
    onResumeReviewClick: () => void handleResumeReview(),
    onSearchMetadataClick: () => setBulkSearchOpen(true),
    onSaveToFilesClick: () => {
      setBulkWriteBackResult(null);
      setBulkWriteBackRename(false);
      setBulkWriteBackDialogOpen(true);
    },
    onOrganizeSelectedClick: () => setBulkOrganizeDialogOpen(true),
    bookOpBlockedReason,
    onLinkAsVersionsClick: () => {
      setMergePrimaryId(selectedAudiobooks[0]?.id || '');
      setMergeDialogOpen(true);
    },
    onCombineIntoOneBookClick: () => {
      setMergePrimaryId(selectedAudiobooks[0]?.id || '');
      setCombineDialogOpen(true);
    },
    onTagClick: () => setBulkTagDialogOpen(true),
    onRateClick: () => setBulkRatingDialogOpen(true),
    onAddToPlaylistClick: () => setBatchPlaylistOpen(true),
    onDeleteSelectedClick: () => setBatchDeleteDialogOpen(true),
    onRestoreSelectedClick: () => void handleBatchRestore(),
    batchRestoreInProgress,
    selectedHasActive,
    selectedHasDeleted,
    selectedHasImport,
  };

  return (
    <Box
      sx={{
        height: '100%',
        display: 'flex',
        flexDirection: 'column',
        overflow: 'hidden',
      }}
    >
      <LibraryToolbar
        onAudienceChanged={() => void loadAudiobooksRef.current()}
        organizeRunning={organizeRunning}
        activeScanOp={activeScanOp}
        activeOrganizeOp={activeOrganizeOp}
        storageDrawerOpen={storageDrawerOpen}
        systemStatus={systemStatus}
        softDeletedCount={softDeletedCount}
        pendingFileRemovals={pendingFileRemovals}
        waitingFileRecords={waitingFileRecords}
        libraryBookCount={libraryBookCount}
        importBookCount={importBookCount}
        librarySizeBytes={librarySizeBytes}
        importSizeBytes={importSizeBytes}
        visibleColumnIds={visibleColumnIds}
        toggleColumn={toggleColumn}
        resetColumnsToDefaults={resetColumnsToDefaults}
        getActiveFilterCount={getActiveFilterCount}
        savedPresets={savedPresets}
        onSaveCurrentAsPreset={handleOpenSavePresetDialog}
        onApplyPreset={handleApplyPreset}
        onRenamePreset={handleOpenRenamePresetDialog}
        onDeletePreset={handleDeletePreset}
        onFetchAllUnmatched={handleFetchAllUnmatched}
        onResumeReview={handleResumeReview}
        onManualImport={handleManualImport}
        onManualPathImport={handleOpenManualPathImport}
        onImportFolder={() => setImportFolderDialogOpen(true)}
        onFilterOpen={() => setFilterOpen(true)}
        onOrganizeLibrary={handleOrganizeLibrary}
        onFullRescan={handleFullRescan}
        onScanEverything={handleScanEverything}
        onPurgeOpen={() => setPurgeDialogOpen(true)}
        onStorageDrawerClose={() => setStorageDrawerOpen(false)}
        navigate={navigate}
      />
      <PendingScanList />
      {/* The series_id filter (book-detail series link) has no control in the
          filter drawer, so it gets its own removable chip. Removing it clears
          only series_id; the URL-write effect then drops the param. */}
      {filters.seriesId !== undefined && (
        <FilterTagBar
          tags={[
            {
              id: `series_id:${filters.seriesId}`,
              label: `Series: ${seriesNameById.get(filters.seriesId) ?? `Series #${filters.seriesId}`}`,
              onRemove: () => handleFiltersChange({ ...filters, seriesId: undefined }),
            },
          ]}
        />
      )}

      <Box sx={{ flex: 1, overflowY: 'auto', minHeight: 0, pb: 3 }}>
        {defaultPreset === 'fingerprints' && (
          <Box sx={{ display: 'flex', gap: 1, mb: 2, px: 2, pt: 2 }}>
            <Button
              variant="contained"
              startIcon={<RefreshIcon />}
              onClick={handleFingerprintRescanFull}
              size="small"
            >
              Full Rescan Fingerprints
            </Button>
            <Button
              variant="outlined"
              startIcon={<CachedIcon />}
              onClick={handleFingerprintRescanMissing}
              size="small"
            >
              Rescan Missing Only
            </Button>
          </Box>
        )}

        {newBooksCount > 0 && (
          <Box sx={{ display: 'flex', justifyContent: 'center', mb: 1 }}>
            <Chip
              color="info"
              label={`${newBooksCount.toLocaleString()} new book${newBooksCount === 1 ? '' : 's'} — show`}
              onClick={showNewBooks}
            />
          </Box>
        )}
        <Box sx={{ display: 'flex', justifyContent: 'flex-end', mb: -1 }}>
          <Tooltip title="Refresh list">
            <IconButton
              size="small"
              aria-label="Refresh list"
              onClick={() => {
                clearLibraryCache();
                void loadAudiobooks();
              }}
            >
              <RefreshIcon fontSize="small" />
            </IconButton>
          </Tooltip>
        </Box>
        <LibraryBookGrid
          audiobooks={audiobooks}
          loading={loading}
          loadError={loadError}
          isRetrying={isRetrying}
          onCancelLoad={handleCancelLoad}
          searchQuery={searchQuery}
          setSearchQuery={setSearchQuery}
          setParsedSearch={handleParsedSearchChange}
          viewMode={viewMode}
          setViewMode={setViewMode}
          sortBy={sortBy}
          seriesFilterActive={filters.seriesId !== undefined}
          handleSortChange={handleSortChange}
          sortOrder={sortOrder}
          setSortOrder={setSortOrder}
          setStorageDrawerOpen={setStorageDrawerOpen}
          importPaths={importPaths}
          handleManualImport={handleManualImport}
          setAddPathDialogOpen={setAddPathDialogOpen}
          handleScanAll={handleScanAll}
          scanningAll={scanningAll}
          page={page}
          setPage={setPage}
          totalPages={totalPages}
          totalCount={totalCount}
          itemsPerPage={itemsPerPage}
          setItemsPerPage={setItemsPerPage}
          allOnPageSelected={allOnPageSelected}
          someOnPageSelected={someOnPageSelected}
          handleToggleSelectAllOnPage={handleToggleSelectAllOnPage}
          hasSelection={hasSelection}
          effectiveSelectedCount={effectiveSelectedCount}
          handleClearSelection={handleClearSelection}
          showSelectAllBanner={showSelectAllBanner}
          handleSelectAllItems={handleSelectAllItems}
          handleEdit={handleEdit}
          handleDelete={handleDelete}
          handleClick={handleClick}
          handleVersionManage={handleVersionManage}
          handleFetchMetadata={handleFetchMetadata}
          handleParseWithAI={handleParseWithAI}
          selectedIds={selectedIds}
          handleToggleSelect={handleToggleSelect}
          onSelectionContextMenu={
            selectedAudiobooks.length > 1 ? (e) => selectionMenu.openAt(e, null) : undefined
          }
          columnDefs={scopedColumnDefs}
          columnWidths={columnWidths}
          handleColumnSortChange={handleColumnSortChange}
          resizeColumn={resizeColumn}
          visibleColumnIds={visibleColumnIds}
          onToggleColumn={toggleColumn}
          softDeletedCount={softDeletedCount}
          softDeletedBreakdown={softDeletedBreakdown}
          softDeletedBooks={softDeletedBooks}
          softDeletedLoading={softDeletedLoading}
          softDeletedExpanded={softDeletedExpanded}
          restoringBookId={restoringBookId}
          purgeInProgress={purgeInProgress}
          purgingBookId={purgingBookId}
          onToggleSoftDeletedExpanded={handleToggleSoftDeletedExpanded}
          loadSoftDeleted={refreshSoftDeleted}
          handleRestoreOne={handleRestoreOne}
          handlePurgeOne={handlePurgeOne}
          discardingBookId={discardingBookId}
          handleDiscardProgressOne={handleDiscardProgressOne}
          discardPrompt={discardPrompt}
          onDiscardPromptClose={() => setDiscardPrompt(null)}
          filterOpen={filterOpen}
          setFilterOpen={setFilterOpen}
          filters={filters}
          handleFiltersChange={handleFiltersChange}
          availableAuthors={availableAuthors}
          availableSeries={availableSeries}
          availableGenres={availableGenres}
          availableLanguages={availableLanguages}
          availableTags={availableTags}
          selectedTags={selectedTags}
          handleTagFilterChange={handleTagFilterChange}
          tagCloudTags={tagCloudTags}
          tagCloudSelected={tagCloudSelected}
          onTagCloudChange={handleTagCloudChange}
          tagCloudEmptyMessage={tagCloudEmptyMessage}
          tagCloudLoading={scopedTagFacets.loading}
          tagCloudError={tagCloudError}
        />

        {hasSelection && (
          <FloatingSelectionBar>
            <BatchToolbar
              {...selectionActions}
              onClearSelection={handleClearSelection}
              extraActions={seesEverything ? <BookAudienceMenu {...audienceProps} /> : null}
            />
          </FloatingSelectionBar>
        )}
        <SelectionContextMenu
          {...selectionActions}
          control={selectionMenu}
          onClearSelection={handleClearSelection}
          onVisibilityClick={
            // The server takes at most 1,000 books in one visibility change.
            seesEverything && selectedAudiobooks.length <= 1000
              ? () => setVisibilityAt(selectionMenu.position)
              : undefined
          }
        />
        {seesEverything && (
          <BookAudienceMenu
            {...audienceProps}
            pointer={{ position: visibilityAt, onClose: () => setVisibilityAt(null) }}
          />
        )}

        {importFolderDialogOpen && (
          <ImportFolderDialog
            open
            onClose={() => setImportFolderDialogOpen(false)}
            onImported={(result) => void handleFolderImported(result)}
          />
        )}
        <LibraryDialogs
          selectedAudiobooks={selectedAudiobooks}
          setSelectedAudiobooks={setSelectedAudiobooks}
          selectedHasActive={selectedHasActive}
          selectedHasImport={selectedHasImport}
          toast={toast}
          loadAudiobooks={loadAudiobooks}
          refreshTags={refreshTags}
          editingAudiobook={editingAudiobook}
          setEditingAudiobook={setEditingAudiobook}
          handleSaveMetadata={handleSaveMetadata}
          batchEditOpen={batchEditOpen}
          setBatchEditOpen={setBatchEditOpen}
          handleBatchSave={handleBatchSave}
          bulkTagDialogOpen={bulkTagDialogOpen}
          setBulkTagDialogOpen={setBulkTagDialogOpen}
          availableTags={availableTags}
          bulkRatingDialogOpen={bulkRatingDialogOpen}
          setBulkRatingDialogOpen={setBulkRatingDialogOpen}
          mergeDialogOpen={mergeDialogOpen}
          setMergeDialogOpen={setMergeDialogOpen}
          mergePrimaryId={mergePrimaryId}
          setMergePrimaryId={setMergePrimaryId}
          mergeInProgress={mergeInProgress}
          bookOpBlockedReason={bookOpBlockedReason}
          handleLinkAsVersions={handleLinkAsVersions}
          combineDialogOpen={combineDialogOpen}
          setCombineDialogOpen={setCombineDialogOpen}
          combineInProgress={combineInProgress}
          combineOverrideTitle={combineOverrideTitle}
          setCombineOverrideTitle={setCombineOverrideTitle}
          combineOverrideAuthor={combineOverrideAuthor}
          setCombineOverrideAuthor={setCombineOverrideAuthor}
          combineOverrideNarrator={combineOverrideNarrator}
          setCombineOverrideNarrator={setCombineOverrideNarrator}
          handleCombineIntoOneBook={handleCombineIntoOneBook}
          batchDeleteDialogOpen={batchDeleteDialogOpen}
          setBatchDeleteDialogOpen={setBatchDeleteDialogOpen}
          batchDeleteInProgress={batchDeleteInProgress}
          handleBatchDelete={handleBatchDelete}
          bulkOrganizeDialogOpen={bulkOrganizeDialogOpen}
          handleCancelBulkOrganize={handleCancelBulkOrganize}
          bulkOrganizeProgress={bulkOrganizeProgress}
          bulkOrganizeInProgress={bulkOrganizeInProgress}
          handleBulkOrganize={handleBulkOrganize}
          bulkWriteBackDialogOpen={bulkWriteBackDialogOpen}
          handleCloseBulkWriteBackDialog={handleCloseBulkWriteBackDialog}
          canOrganize={canOrganize}
          bulkWriteBackRename={bulkWriteBackRename}
          setBulkWriteBackRename={setBulkWriteBackRename}
          bulkWriteBackForce={bulkWriteBackForce}
          setBulkWriteBackForce={setBulkWriteBackForce}
          bulkWriteBackResult={bulkWriteBackResult}
          bulkWriteBackInProgress={bulkWriteBackInProgress}
          handleBulkWriteBack={handleBulkWriteBack}
          bulkSaveAllDialogOpen={bulkSaveAllDialogOpen}
          handleCloseBulkSaveAllDialog={handleCloseBulkSaveAllDialog}
          bulkSaveAllEstimate={bulkSaveAllEstimate}
          bulkSaveAllRename={bulkSaveAllRename}
          setBulkSaveAllRename={setBulkSaveAllRename}
          bulkSaveAllStarting={bulkSaveAllStarting}
          handleBulkSaveAll={handleBulkSaveAll}
          duplicateDialog={duplicateDialog}
          handleDuplicateAction={handleDuplicateAction}
          bulkOrganizeError={bulkOrganizeError}
          handleCloseOrganizeError={handleCloseOrganizeError}
          handleOrganizeRollback={handleOrganizeRollback}
          importFileDialogOpen={importFileDialogOpen}
          setImportFileDialogOpen={setImportFileDialogOpen}
          importFilePath={importFilePath}
          setImportFilePath={setImportFilePath}
          handleAddImportFilePath={handleAddImportFilePath}
          importFilePaths={importFilePaths}
          handleToggleImportFilePath={handleToggleImportFilePath}
          handleRemoveImportFilePath={handleRemoveImportFilePath}
          importFileOrganize={importFileOrganize}
          setImportFileOrganize={setImportFileOrganize}
          importFileInProgress={importFileInProgress}
          handleImportFile={handleImportFile}
          manualImportDialogOpen={manualImportDialogOpen}
          setManualImportDialogOpen={setManualImportDialogOpen}
          manualImportPath={manualImportPath}
          setManualImportPath={setManualImportPath}
          manualImportError={manualImportError}
          manualImportInProgress={manualImportInProgress}
          manualImportOp={manualImportOp}
          handleManualPathImport={handleManualPathImport}
          bulkSearchOpen={bulkSearchOpen}
          setBulkSearchOpen={setBulkSearchOpen}
          versionManagingAudiobook={versionManagingAudiobook}
          versionManagementOpen={versionManagementOpen}
          handleVersionManagementClose={handleVersionManagementClose}
          handleVersionUpdate={handleVersionUpdate}
          deleteDialogOpen={deleteDialogOpen}
          handleCloseDeleteDialog={handleCloseDeleteDialog}
          bookPendingDelete={bookPendingDelete}
          deleteOptions={deleteOptions}
          setDeleteOptions={setDeleteOptions}
          deleteInProgress={deleteInProgress}
          handleConfirmDelete={handleConfirmDelete}
          purgeDialogOpen={purgeDialogOpen}
          setPurgeDialogOpen={setPurgeDialogOpen}
          purgeRun={purgeRun}
          onFileRecordsForgotten={() => void refreshSoftDeleted()}
          addPathDialogOpen={addPathDialogOpen}
          setAddPathDialogOpen={setAddPathDialogOpen}
          showServerBrowser={showServerBrowser}
          setShowServerBrowser={setShowServerBrowser}
          newImportPath={newImportPath}
          setNewImportPath={setNewImportPath}
          handleAddImportPath={handleAddImportPath}
          addPathGate={addPathGate}
          handleServerBrowserSelect={handleServerBrowserSelect}
          importPaths={importPaths}
          importPathsExpanded={importPathsExpanded}
          setImportPathsExpanded={setImportPathsExpanded}
          scanningAll={scanningAll}
          handleScanAll={handleScanAll}
          scanningPathId={scanningPathId}
          handleScanImportPath={handleScanImportPath}
          removingPathId={removingPathId}
          handleRemoveImportPath={handleRemoveImportPath}
          batchPlaylistOpen={batchPlaylistOpen}
          setBatchPlaylistOpen={setBatchPlaylistOpen}
        />

        <Dialog open={presetDialogOpen} onClose={handleClosePresetDialog}>
          <DialogTitle>
            {editingPresetId ? 'Rename preset' : 'Save current filters as preset'}
          </DialogTitle>
          <DialogContent>
            <TextField
              autoFocus
              margin="dense"
              label="Preset name"
              fullWidth
              value={presetDialogName}
              onChange={(e) => setPresetDialogName(e.target.value)}
            />
          </DialogContent>
          <DialogActions>
            <Button onClick={handleClosePresetDialog}>Cancel</Button>
            <Button
              onClick={handleConfirmPresetDialog}
              disabled={!presetDialogName.trim()}
              variant="contained"
            >
              Save
            </Button>
          </DialogActions>
        </Dialog>
      </Box>
    </Box>
  );
};
