// file: web/src/components/library/LibraryBookGrid.tsx
// guid: c3d4e5f6-a7b8-9012-cdef-123456789012

import {
  Typography,
  Box,
  Button,
  Stack,
  Chip,
  Paper,
  Alert,
  AlertTitle,
  TextField,
  FormControlLabel,
  Checkbox,
  MenuItem,
  Pagination,
  CircularProgress,
} from '@mui/material';
import {
  Upload as UploadIcon,
  FolderOpen as FolderOpenIcon,
  Add as AddIcon,
  Refresh as RefreshIcon,
} from '@mui/icons-material';
import { FilterPanel } from '../FilterPanel';
import { BookGrid } from '../BookGrid';
import { FilterSidebar } from '../audiobooks/FilterSidebar';
import type { PurgeBreakdown } from '../../services/api';
import type { LibrarySoftDeletedSectionProps } from './LibrarySoftDeletedSection';
import { LibrarySoftDeletedSection } from './LibrarySoftDeletedSection';
import { TagCloud } from './TagCloud';
import type { ColumnDefinition } from '../../config/columnDefinitions';
import type { Audiobook, FilterOptions, SortField } from '../../types';
import { SortOrder } from '../../types';
import type { ViewMode } from '../audiobooks/SearchBar';
import type { ParsedSearch } from '../../utils/searchParser';
import type { ImportPath } from '../../pages/libraryTypes';
import { STORAGE_KEYS } from '../../lib/storageKeys';
import { libraryContentState, queryErrorMessage } from './libraryContentState';
import { isSortAvailable } from '../../config/columnDefinitions';

// Sort keys offered by the grid-view "Sort by" control. These are SERVER sort
// keys (memdb summary indexes): the backend sorts before pagination, so
// descending page 1 really holds the library's last items.
const LIBRARY_SORT_OPTIONS = [
  { value: 'title', label: 'Title' },
  { value: 'author', label: 'Author' },
  { value: 'series', label: 'Series' },
  { value: 'series_position', label: 'Series position' },
  { value: 'year', label: 'Year' },
  // added_at, not created_at: an organize copy's row is created at organize
  // time, and "Date added" means when the book was added.
  { value: 'added_at', label: 'Date added' },
  { value: 'duration_seconds', label: 'Duration' },
];

// Series position is offered only in a series view (see isSortAvailable).
const LIBRARY_SORT_OPTIONS_UNSCOPED = LIBRARY_SORT_OPTIONS.filter((o) =>
  isSortAvailable(o.value, false)
);

interface LibraryBookGridProps {
  audiobooks: Audiobook[];
  loading: boolean;
  /**
   * Non-null when the most recent load failed. Gates the empty state: an empty
   * `audiobooks` array with a load error means "we could not fetch", NOT "the
   * library is empty", and the two must never look the same to the user.
   */
  loadError?: Error | null;
  /** True while a failed load is waiting on its retry backoff. */
  isRetrying?: boolean;
  onCancelLoad?: () => void;
  searchQuery: string;
  setSearchQuery: (q: string) => void;
  setParsedSearch: (p: ParsedSearch) => void;
  viewMode: ViewMode;
  setViewMode: (m: ViewMode) => void;
  sortBy: SortField;
  /** True when a series_id filter narrows the listing; gates the series-position sort. */
  seriesFilterActive?: boolean;
  handleSortChange: (s: SortField) => void;
  sortOrder: SortOrder;
  setSortOrder: (o: SortOrder) => void;
  setStorageDrawerOpen: (open: boolean) => void;
  importPaths: ImportPath[];
  handleManualImport: () => void;
  setAddPathDialogOpen: (open: boolean) => void;
  handleScanAll: () => void;
  scanningAll: boolean;
  page: number;
  setPage: (n: number) => void;
  totalPages: number;
  totalCount: number;
  itemsPerPage: number;
  setItemsPerPage: (n: number) => void;
  allOnPageSelected: boolean;
  someOnPageSelected: boolean;
  handleToggleSelectAllOnPage: () => void;
  hasSelection: boolean;
  effectiveSelectedCount: number;
  handleClearSelection: () => void;
  showSelectAllBanner: boolean;
  handleSelectAllItems: () => void;
  handleEdit: (book: Audiobook) => void;
  handleDelete: (book: Audiobook) => void;
  handleClick: (book: Audiobook) => void;
  handleVersionManage: (book: Audiobook) => void;
  handleFetchMetadata: (book: Audiobook) => void;
  handleParseWithAI: (book: Audiobook) => void;
  selectedIds: Set<string>;
  handleToggleSelect: (book: Audiobook, event?: React.MouseEvent) => void;
  /** Right-click on a selected book, while several are selected. */
  onSelectionContextMenu?: (event: React.MouseEvent<HTMLElement>) => void;
  columnDefs: ColumnDefinition[];
  columnWidths: Record<string, number>;
  handleColumnSortChange: (key: string, order: 'asc' | 'desc') => void;
  resizeColumn: (id: string, width: number) => void;
  visibleColumnIds?: string[];
  onToggleColumn?: (columnId: string) => void;
  softDeletedCount: number;
  softDeletedBreakdown?: PurgeBreakdown | null;
  softDeletedBooks: Audiobook[];
  softDeletedLoading: boolean;
  softDeletedExpanded: boolean;
  restoringBookId: string | null;
  purgeInProgress: boolean;
  purgingBookId: string | null;
  onToggleSoftDeletedExpanded: () => void;
  loadSoftDeleted: () => void;
  handleRestoreOne: LibrarySoftDeletedSectionProps['onRestoreOne'];
  handlePurgeOne: LibrarySoftDeletedSectionProps['onPurgeOne'];
  discardingBookId?: string | null;
  handleDiscardProgressOne?: LibrarySoftDeletedSectionProps['onDiscardProgressOne'];
  discardPrompt?: LibrarySoftDeletedSectionProps['discardPrompt'];
  onDiscardPromptClose?: LibrarySoftDeletedSectionProps['onDiscardPromptClose'];
  filterOpen: boolean;
  setFilterOpen: (open: boolean) => void;
  filters: FilterOptions;
  handleFiltersChange: (f: FilterOptions) => void;
  availableAuthors: string[];
  availableSeries: string[];
  availableGenres: string[];
  availableLanguages: string[];
  availableTags: Array<{ tag: string; count: number }>;
  selectedTags: string[];
  handleTagFilterChange: (tags: string[]) => void;
  /**
   * Browse-by-Tag chips. Scoped to the current result set by Library.tsx;
   * when omitted the cloud falls back to the library-wide availableTags /
   * selectedTags / handleTagFilterChange (FilterSidebar keeps those).
   */
  tagCloudTags?: Array<{ tag: string; count: number }>;
  tagCloudSelected?: string[];
  onTagCloudChange?: (tags: string[]) => void;
  /** Shown in place of the chips when the current results show no tags. */
  tagCloudEmptyMessage: string;
  /** Facets answer for the current results is outstanding. */
  tagCloudLoading?: boolean;
  /** Set when the current results' facets request failed. */
  tagCloudError?: string;
}

export const LibraryBookGrid = ({
  audiobooks,
  loading,
  loadError,
  isRetrying,
  onCancelLoad,
  searchQuery,
  setSearchQuery,
  setParsedSearch,
  viewMode,
  setViewMode,
  sortBy,
  seriesFilterActive = false,
  sortOrder,
  setStorageDrawerOpen,
  importPaths,
  handleManualImport,
  setAddPathDialogOpen,
  handleScanAll,
  scanningAll,
  page,
  setPage,
  totalPages,
  totalCount,
  itemsPerPage,
  setItemsPerPage,
  allOnPageSelected,
  someOnPageSelected,
  handleToggleSelectAllOnPage,
  hasSelection,
  effectiveSelectedCount,
  handleClearSelection,
  showSelectAllBanner,
  handleSelectAllItems,
  handleEdit,
  handleDelete,
  handleClick,
  handleVersionManage,
  handleFetchMetadata,
  handleParseWithAI,
  selectedIds,
  handleToggleSelect,
  onSelectionContextMenu,
  columnDefs,
  columnWidths,
  handleColumnSortChange,
  resizeColumn,
  visibleColumnIds,
  onToggleColumn,
  softDeletedCount,
  softDeletedBreakdown,
  softDeletedBooks,
  softDeletedLoading,
  softDeletedExpanded,
  restoringBookId,
  purgeInProgress,
  purgingBookId,
  onToggleSoftDeletedExpanded,
  loadSoftDeleted,
  handleRestoreOne,
  handlePurgeOne,
  discardingBookId,
  handleDiscardProgressOne,
  discardPrompt,
  onDiscardPromptClose,
  filterOpen,
  setFilterOpen,
  filters,
  handleFiltersChange,
  availableAuthors,
  availableSeries,
  availableGenres,
  availableLanguages,
  availableTags,
  selectedTags,
  handleTagFilterChange,
  tagCloudTags,
  tagCloudSelected,
  onTagCloudChange,
  tagCloudEmptyMessage,
  tagCloudLoading,
  tagCloudError,
}: LibraryBookGridProps) => (
  <>
    {libraryContentState({ bookCount: audiobooks.length, loading, loadError, searchQuery }) ===
    'reconnecting' ? (
      <Paper sx={{ p: 4, textAlign: 'center', bgcolor: 'background.default' }}>
        <CircularProgress sx={{ mb: 2 }} />
        <Alert severity="info" sx={{ textAlign: 'center' }}>
          <AlertTitle>Loading your library…</AlertTitle>
          {isRetrying
            ? "Can't reach the server right now — retrying automatically. This is normal for up to a minute after an update while the library loads."
            : 'Waiting for the server to respond.'}
        </Alert>
      </Paper>
    ) : libraryContentState({ bookCount: audiobooks.length, loading, loadError, searchQuery }) ===
      'empty' ? (
      <Paper sx={{ p: 4, textAlign: 'center', bgcolor: 'background.default' }}>
        <FolderOpenIcon sx={{ fontSize: 80, color: 'text.secondary', mb: 2 }} />
        <Alert severity="info" sx={{ textAlign: 'center' }}>
          <AlertTitle>No Audiobooks Found</AlertTitle>
          {importPaths.length === 0 ? (
            <>
              You haven't added any import paths yet. Get started by:
              <ul style={{ marginTop: 8, marginBottom: 0, textAlign: 'left' }}>
                <li>Importing individual audiobook files using the "Import Files" button below</li>
                <li>
                  Adding import paths using the "Add Import Path" button below (watches folders for
                  new files)
                </li>
              </ul>
            </>
          ) : (
            <>
              No audiobooks found in your library. Try:
              <ul style={{ marginTop: 8, marginBottom: 0, textAlign: 'left' }}>
                <li>Scanning your import paths using the "Scan All" button below</li>
                <li>Adding more import paths where audiobooks are located</li>
              </ul>
            </>
          )}
        </Alert>
        <Box sx={{ mt: 3 }}>
          <Button
            variant="contained"
            size="large"
            startIcon={<UploadIcon />}
            onClick={handleManualImport}
            sx={{ mr: 2 }}
          >
            Import Files
          </Button>
          <Button
            variant="outlined"
            size="large"
            startIcon={<AddIcon />}
            onClick={() => setAddPathDialogOpen(true)}
            sx={{ mr: 2 }}
          >
            Add Import Path
          </Button>
          {importPaths.length > 0 && (
            <Button
              variant="outlined"
              size="large"
              startIcon={scanningAll ? <CircularProgress size={20} /> : <RefreshIcon />}
              onClick={handleScanAll}
              disabled={scanningAll}
            >
              {scanningAll ? 'Scanning...' : 'Scan All'}
            </Button>
          )}
        </Box>
      </Paper>
    ) : (
      <Stack spacing={1.5}>
        <FilterPanel
          searchQuery={searchQuery}
          onSearchChange={setSearchQuery}
          onParsedSearchChange={setParsedSearch}
          viewMode={viewMode}
          onViewModeChange={setViewMode}
          onLibraryInfoClick={() => setStorageDrawerOpen(true)}
          sortBy={sortBy}
          sortOrder={sortOrder === SortOrder.Ascending ? 'asc' : 'desc'}
          sortOptions={seriesFilterActive ? LIBRARY_SORT_OPTIONS : LIBRARY_SORT_OPTIONS_UNSCOPED}
          onSortChange={handleColumnSortChange}
          searchErrorText={queryErrorMessage(loadError)}
        />

        {/* Always mounted: a panel that appears when facets answer pushes the
            Select All bar and card checkboxes down mid-click. TagCloud renders
            its own loading / error / empty body at a reserved height. */}
        <TagCloud
          availableTags={tagCloudTags ?? availableTags}
          selectedTags={tagCloudSelected ?? selectedTags}
          onTagsChange={onTagCloudChange ?? handleTagFilterChange}
          emptyMessage={tagCloudEmptyMessage}
          loading={tagCloudLoading}
          errorMessage={tagCloudError}
          errorIsSecondary={Boolean(queryErrorMessage(loadError))}
        />

        {/* Select All bar — always visible */}
        <Stack
          direction="row"
          spacing={1}
          sx={{
            alignItems: 'center',
            px: 0.5,
            mt: -0.5,
            mb: -1,
          }}
        >
          <FormControlLabel
            control={
              <Checkbox
                checked={allOnPageSelected}
                indeterminate={someOnPageSelected && !allOnPageSelected}
                onChange={handleToggleSelectAllOnPage}
                size="small"
              />
            }
            label={
              <Typography
                variant="body2"
                sx={{
                  color: 'text.secondary',
                }}
              >
                Select All
              </Typography>
            }
          />
          {hasSelection && (
            <>
              <Chip
                label={`${effectiveSelectedCount.toLocaleString()} selected`}
                size="small"
                color="primary"
              />
              <Button size="small" variant="text" onClick={handleClearSelection}>
                Deselect
              </Button>
            </>
          )}
        </Stack>

        {/* Gmail-style "Select all X items" banner */}
        {showSelectAllBanner && (
          <Box
            sx={{
              py: 0.75,
              px: 2,
              bgcolor: 'action.selected',
              borderRadius: 1,
              textAlign: 'center',
              mb: 0.5,
            }}
          >
            <Typography variant="body2" component="span">
              All {audiobooks.length} items on this page are selected.{' '}
            </Typography>
            <Button
              size="small"
              variant="text"
              sx={{ textTransform: 'none', fontWeight: 'bold' }}
              onClick={() => handleSelectAllItems()}
            >
              {`Select all ${totalCount.toLocaleString()} items`}
            </Button>
          </Box>
        )}

        {/* Banner when all items are selected across pages */}
        {effectiveSelectedCount >= totalCount && totalCount > audiobooks.length && (
          <Box
            sx={{
              py: 0.75,
              px: 2,
              bgcolor: 'action.selected',
              borderRadius: 1,
              textAlign: 'center',
              mb: 0.5,
            }}
          >
            <Typography variant="body2" component="span">
              All {totalCount.toLocaleString()} items are selected.{' '}
            </Typography>
            <Button
              size="small"
              variant="text"
              sx={{ textTransform: 'none' }}
              onClick={handleClearSelection}
            >
              Clear selection
            </Button>
          </Box>
        )}

        {queryErrorMessage(loadError) && !loading ? (
          // A rejected query has no results — the list below would be the
          // PREVIOUS query's books, which is the silent-wrong-answer this
          // grammar exists to end. Say so instead.
          <Alert severity="error" data-testid="library-query-error">
            <AlertTitle>This search could not run</AlertTitle>
            {queryErrorMessage(loadError)}
          </Alert>
        ) : audiobooks.length === 0 && !loading && searchQuery ? (
          <Paper sx={{ p: 4, textAlign: 'center' }}>
            <Typography
              variant="h6"
              sx={{
                color: 'text.secondary',
              }}
            >
              No results for "{searchQuery}"
            </Typography>
            <Typography
              variant="body2"
              sx={{
                color: 'text.secondary',
                mt: 1,
              }}
            >
              Try a different search term or clear the search to see all books.
            </Typography>
            <Button variant="outlined" sx={{ mt: 2 }} onClick={() => setSearchQuery('')}>
              Clear Search
            </Button>
          </Paper>
        ) : (
          <BookGrid
            audiobooks={audiobooks}
            loading={loading}
            onCancelLoad={onCancelLoad}
            viewMode={viewMode}
            page={page}
            totalPages={totalPages}
            itemsPerPage={itemsPerPage}
            onPageChange={setPage}
            onEdit={handleEdit}
            onDelete={handleDelete}
            onClick={handleClick}
            onVersionManage={handleVersionManage}
            onFetchMetadata={handleFetchMetadata}
            onParseWithAI={handleParseWithAI}
            selectedIds={selectedIds}
            onToggleSelect={handleToggleSelect}
            onSelectionContextMenu={onSelectionContextMenu}
            columns={columnDefs}
            columnWidths={columnWidths}
            sortBy={sortBy}
            sortOrder={sortOrder}
            onSortChange={handleColumnSortChange}
            onColumnResize={resizeColumn}
            onSelectAll={handleToggleSelectAllOnPage}
            visibleColumnIds={visibleColumnIds}
            onToggleColumn={onToggleColumn}
            onFiltersChange={handleFiltersChange}
          />
        )}

        {!loading && (
          <Stack
            direction={{ xs: 'column', sm: 'row' }}
            spacing={2}
            sx={{
              alignItems: 'center',
              justifyContent: 'center',
              mt: 4,
            }}
          >
            <TextField
              select
              size="small"
              label="Items per page"
              value={itemsPerPage}
              onChange={(e) => {
                const val = Number(e.target.value);
                setItemsPerPage(val);
                localStorage.setItem(STORAGE_KEYS.LIBRARY_ITEMS_PER_PAGE, String(val));
              }}
              sx={{ minWidth: 150 }}
            >
              <MenuItem value={20}>20</MenuItem>
              <MenuItem value={50}>50</MenuItem>
              <MenuItem value={100}>100</MenuItem>
              <MenuItem value={250}>250</MenuItem>
              <MenuItem value={500}>500</MenuItem>
              <MenuItem value={1000}>1000</MenuItem>
            </TextField>
            {totalPages > 1 && (
              <Pagination
                count={totalPages}
                page={page}
                onChange={(_, value) => setPage(value)}
                color="primary"
                siblingCount={3}
              />
            )}
          </Stack>
        )}
      </Stack>
    )}

    <LibrarySoftDeletedSection
      softDeletedCount={softDeletedCount}
      purgeBreakdown={softDeletedBreakdown}
      softDeletedBooks={softDeletedBooks}
      softDeletedLoading={softDeletedLoading}
      softDeletedExpanded={softDeletedExpanded}
      restoringBookId={restoringBookId}
      purgeInProgress={purgeInProgress}
      purgingBookId={purgingBookId}
      onToggleExpanded={onToggleSoftDeletedExpanded}
      onRefresh={loadSoftDeleted}
      onRestoreOne={handleRestoreOne}
      onPurgeOne={handlePurgeOne}
      discardingBookId={discardingBookId}
      onDiscardProgressOne={handleDiscardProgressOne}
      discardPrompt={discardPrompt}
      onDiscardPromptClose={onDiscardPromptClose}
    />

    <FilterSidebar
      open={filterOpen}
      onClose={() => setFilterOpen(false)}
      filters={filters}
      onFiltersChange={handleFiltersChange}
      authors={availableAuthors}
      series={availableSeries}
      genres={availableGenres}
      languages={availableLanguages}
      availableTags={availableTags}
      selectedTags={selectedTags}
      onTagsChange={handleTagFilterChange}
    />
  </>
);
