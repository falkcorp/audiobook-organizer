// file: web/src/components/library/LibraryToolbar.tsx
// guid: b2c3d4e5-f6a7-8901-bcde-f12345678901

import { useState } from 'react';
import {
  Typography,
  Box,
  Button,
  Stack,
  Chip,
  LinearProgress,
  CircularProgress,
  Drawer,
  Divider,
  Menu,
  MenuItem,
  ListItemText,
  IconButton,
  ButtonGroup,
} from '@mui/material';
import {
  FilterList as FilterListIcon,
  Upload as UploadIcon,
  DriveFolderUpload as ManualImportIcon,
  CreateNewFolder as ImportFolderIcon,
  Delete as DeleteSweepIcon,
  Refresh as RefreshIcon,
  Bookmark as BookmarkIcon,
  Edit as EditIcon,
  Close as CloseIcon,
  ArrowDropDown as ArrowDropDownIcon,
} from '@mui/icons-material';
import { ColumnChooser } from '../audiobooks/ColumnChooser';
import { BatchToolbar } from '../BatchToolbar';
import { BookAudienceMenu } from '../audiobooks/BookAudienceMenu';
import { ShowExplicitSwitch } from './ShowExplicitSwitch';
import { useContentPreferences } from '../../hooks/useContentPreferences';
import { useToast } from '../toast/ToastProvider';
import type { Audiobook } from '../../types';
import * as api from '../../services/api';
import type { SavedFilterPreset } from '../../services/api';
import { activityOpPath } from '../../lib/pagePaths';

interface LibraryToolbarProps {
  hasSelection: boolean;
  selectedAudiobooks: Audiobook[];
  batchRestoreInProgress: boolean;
  selectedHasActive: boolean;
  selectedHasDeleted: boolean;
  selectedHasImport: boolean;
  organizeRunning: boolean;
  activeScanOp: api.Operation | null;
  activeOrganizeOp: api.Operation | null;
  storageDrawerOpen: boolean;
  systemStatus: api.SystemStatus | null;
  softDeletedCount: number;
  /**
   * Files an earlier purge pass decided to remove and did not finish. The purge
   * dialog can finish them with the trash empty, so they keep "Purge Deleted"
   * enabled. null = unknown (the server could not read them): enabled too, since
   * opening the dialog changes nothing and its preview counts them itself.
   */
  pendingFileRemovals: number | null;
  /**
   * Earlier-pass removals waiting for a folder that is missing or empty (not in
   * `pendingFileRemovals`). A purge cannot finish them, but the dialog is where
   * the owner forgets their records, so they keep "Purge Deleted" enabled.
   * null = unknown: enabled too.
   */
  waitingFileRecords: number | null;
  libraryBookCount: number;
  importBookCount: number;
  librarySizeBytes: number;
  importSizeBytes: number;
  visibleColumnIds: string[];
  toggleColumn: (id: string) => void;
  resetColumnsToDefaults: () => void;
  getActiveFilterCount: () => number;
  savedPresets: SavedFilterPreset[];
  onSaveCurrentAsPreset: () => void;
  onApplyPreset: (preset: SavedFilterPreset) => void;
  onRenamePreset: (preset: SavedFilterPreset) => void;
  onDeletePreset: (preset: SavedFilterPreset) => void;
  onBatchEdit: () => void;
  onFetchReview: () => Promise<void>;
  onFetchAllUnmatched: () => Promise<void>;
  onResumeReview: () => Promise<void>;
  onSearchMetadata: () => void;
  onSaveToFiles: () => void;
  onOrganizeSelected: () => void;
  /** Why merge/combine is blocked for this selection (a running operation covers some of it), or null. */
  bookOpBlockedReason?: string | null;
  onMergeAsVersions: () => void;
  onCombineIntoOneBook: () => void;
  onTagClick: () => void;
  onRateClick: () => void;
  onDeleteSelected: () => void;
  onRestoreSelected: () => void;
  onManualImport: () => void;
  onManualPathImport: () => void;
  onImportFolder: () => void;
  onFilterOpen: () => void;
  onOrganizeLibrary: () => void;
  onFullRescan: () => void;
  onScanEverything: () => void;
  onPurgeOpen: () => void;
  onStorageDrawerClose: () => void;
  navigate: (path: string) => void;
  /** Reloads the list after a visibility or explicit-content change. */
  onAudienceChanged?: () => void;
}

export const LibraryToolbar = ({
  hasSelection,
  selectedAudiobooks,
  batchRestoreInProgress,
  selectedHasActive,
  selectedHasDeleted,
  selectedHasImport,
  organizeRunning,
  activeScanOp,
  activeOrganizeOp,
  storageDrawerOpen,
  systemStatus,
  softDeletedCount,
  pendingFileRemovals,
  waitingFileRecords,
  libraryBookCount,
  importBookCount,
  librarySizeBytes,
  importSizeBytes,
  visibleColumnIds,
  toggleColumn,
  resetColumnsToDefaults,
  getActiveFilterCount,
  savedPresets,
  onSaveCurrentAsPreset,
  onApplyPreset,
  onRenamePreset,
  onDeletePreset,
  onBatchEdit,
  onFetchReview,
  onFetchAllUnmatched,
  onResumeReview,
  onSearchMetadata,
  onSaveToFiles,
  onOrganizeSelected,
  bookOpBlockedReason = null,
  onMergeAsVersions,
  onCombineIntoOneBook,
  onTagClick,
  onRateClick,
  onDeleteSelected,
  onRestoreSelected,
  onManualImport,
  onManualPathImport,
  onImportFolder,
  onFilterOpen,
  onOrganizeLibrary,
  onFullRescan,
  onScanEverything,
  onPurgeOpen,
  onStorageDrawerClose,
  navigate,
  onAudienceChanged,
}: LibraryToolbarProps) => {
  const seesEverything = useContentPreferences().prefs?.sees_everything ?? false;
  const [presetsMenuAnchor, setPresetsMenuAnchor] = useState<null | HTMLElement>(null);
  const [rescanMenuAnchor, setRescanMenuAnchor] = useState<null | HTMLElement>(null);
  const presetsMenuOpen = Boolean(presetsMenuAnchor);
  const closePresetsMenu = () => setPresetsMenuAnchor(null);
  const { toast } = useToast();

  // TASK-115: a cancel (now POST /api/core/v1/tasks/runs/{id}/cancel) is refused
  // for a run that has already finished or that the server never heard of — a race any
  // user can trigger by clicking Cancel right as the progress bar completes.
  // Report it instead of letting the rejection go unhandled, mirroring the
  // try/catch + toast pattern in ITunesImport.tsx's cancel button.
  const handleCancelOp = async (opId: string) => {
    try {
      await api.cancelOperation(opId);
    } catch {
      toast('Failed to cancel operation — it may have already finished', 'error');
    }
  };

  return (
    <>
      {/* Unified toolbar — sticky, shows library actions or batch actions based on selection */}
      <Box
        sx={{
          p: 1.5,
          mb: 2,
          position: 'sticky',
          top: 0,
          zIndex: 10,
          boxShadow: 2,
          bgcolor: 'background.paper',
          borderRadius: 1,
        }}
      >
        {hasSelection ? (
          /* Batch actions mode */
          <BatchToolbar
            selectedCount={selectedAudiobooks.length}
            onBatchEditClick={onBatchEdit}
            onFetchReviewClick={onFetchReview}
            onResumeReviewClick={onResumeReview}
            onSearchMetadataClick={onSearchMetadata}
            onSaveToFilesClick={onSaveToFiles}
            onOrganizeSelectedClick={onOrganizeSelected}
            bookOpBlockedReason={bookOpBlockedReason}
            onMergeAsVersionsClick={onMergeAsVersions}
            onCombineIntoOneBookClick={onCombineIntoOneBook}
            onTagClick={onTagClick}
            onRateClick={onRateClick}
            onDeleteSelectedClick={onDeleteSelected}
            onRestoreSelectedClick={onRestoreSelected}
            batchRestoreInProgress={batchRestoreInProgress}
            selectedHasActive={selectedHasActive}
            selectedHasDeleted={selectedHasDeleted}
            selectedHasImport={selectedHasImport}
            selectedAudiobooksLength={selectedAudiobooks.length}
            extraActions={
              seesEverything ? (
                <BookAudienceMenu
                  bookIds={selectedAudiobooks.map((b) => b.id)}
                  onChanged={onAudienceChanged}
                />
              ) : null
            }
          />
        ) : (
          /* Library actions mode */
          <Stack
            direction="row"
            spacing={1}
            sx={{
              alignItems: 'center',
              flexWrap: 'wrap',
            }}
          >
            <Typography variant="h6" sx={{ mr: 1 }}>
              Library
            </Typography>
            <ShowExplicitSwitch onChanged={onAudienceChanged} />
            <Button
              startIcon={<UploadIcon />}
              onClick={onManualImport}
              variant="contained"
              size="small"
            >
              Import Files
            </Button>
            <Button
              startIcon={<ManualImportIcon />}
              onClick={onManualPathImport}
              variant="outlined"
              size="small"
            >
              Manual import
            </Button>
            <Button
              startIcon={<ImportFolderIcon />}
              onClick={onImportFolder}
              variant="outlined"
              size="small"
            >
              Import folder
            </Button>
            <Button
              startIcon={<FilterListIcon />}
              onClick={onFilterOpen}
              variant="outlined"
              size="small"
            >
              Filters
              {getActiveFilterCount() > 0 && (
                <Chip
                  label={getActiveFilterCount()}
                  size="small"
                  color="primary"
                  sx={{ ml: 0.5, height: 18 }}
                />
              )}
            </Button>
            <Button
              startIcon={<BookmarkIcon />}
              onClick={(e) => setPresetsMenuAnchor(e.currentTarget)}
              variant="outlined"
              size="small"
            >
              Presets
              {savedPresets.length > 0 && (
                <Chip
                  label={savedPresets.length}
                  size="small"
                  color="primary"
                  sx={{ ml: 0.5, height: 18 }}
                />
              )}
            </Button>
            <Menu anchorEl={presetsMenuAnchor} open={presetsMenuOpen} onClose={closePresetsMenu}>
              <MenuItem
                onClick={() => {
                  closePresetsMenu();
                  onSaveCurrentAsPreset();
                }}
              >
                Save current filters as preset...
              </MenuItem>
              {savedPresets.length > 0 && <Divider />}
              {savedPresets.map((preset) => (
                <MenuItem
                  key={preset.id}
                  onClick={() => {
                    closePresetsMenu();
                    onApplyPreset(preset);
                  }}
                >
                  <ListItemText>{preset.name}</ListItemText>
                  <IconButton
                    size="small"
                    aria-label={`Rename ${preset.name}`}
                    onClick={(e) => {
                      e.stopPropagation();
                      closePresetsMenu();
                      onRenamePreset(preset);
                    }}
                  >
                    <EditIcon fontSize="inherit" />
                  </IconButton>
                  <IconButton
                    size="small"
                    aria-label={`Delete ${preset.name}`}
                    onClick={(e) => {
                      e.stopPropagation();
                      closePresetsMenu();
                      onDeletePreset(preset);
                    }}
                  >
                    <CloseIcon fontSize="inherit" />
                  </IconButton>
                </MenuItem>
              ))}
            </Menu>
            <ColumnChooser
              visibleColumnIds={visibleColumnIds}
              onToggleColumn={toggleColumn}
              onResetDefaults={resetColumnsToDefaults}
            />
            <Button
              variant="outlined"
              size="small"
              startIcon={organizeRunning ? <CircularProgress size={16} /> : undefined}
              disabled={organizeRunning}
              onClick={onOrganizeLibrary}
            >
              {organizeRunning ? 'Organizing…' : 'Organize Library'}
            </Button>
            <ButtonGroup variant="outlined" size="small" disabled={activeScanOp !== null}>
              <Button
                startIcon={activeScanOp !== null ? <CircularProgress size={16} /> : <RefreshIcon />}
                onClick={onFullRescan}
              >
                {activeScanOp !== null ? 'Scanning…' : 'Full Rescan'}
              </Button>
              <Button
                size="small"
                onClick={(e) => setRescanMenuAnchor(e.currentTarget)}
                aria-label="More rescan options"
              >
                <ArrowDropDownIcon fontSize="small" />
              </Button>
            </ButtonGroup>
            <Menu
              anchorEl={rescanMenuAnchor}
              open={Boolean(rescanMenuAnchor)}
              onClose={() => setRescanMenuAnchor(null)}
            >
              <MenuItem
                onClick={() => {
                  setRescanMenuAnchor(null);
                  onScanEverything();
                }}
              >
                <ListItemText
                  primary="Scan Everything"
                  secondary="Include the library root, but skip unchanged files (fast)"
                />
              </MenuItem>
            </Menu>
            <Button variant="outlined" size="small" onClick={onFetchAllUnmatched}>
              Fetch Unmatched
            </Button>
            <Button
              variant="contained"
              size="small"
              onClick={onResumeReview}
              title="Open review dialog for books with cached metadata candidates"
            >
              Review Matches
            </Button>
            <Button
              startIcon={<DeleteSweepIcon />}
              onClick={onPurgeOpen}
              variant="outlined"
              size="small"
              color="secondary"
              disabled={
                softDeletedCount === 0 && pendingFileRemovals === 0 && waitingFileRecords === 0
              }
            >
              Purge Deleted
              {softDeletedCount > 0
                ? ` (${softDeletedCount})`
                : pendingFileRemovals !== null && pendingFileRemovals > 0
                  ? ` (${pendingFileRemovals} ${pendingFileRemovals === 1 ? 'file' : 'files'} left)`
                  : waitingFileRecords !== null && waitingFileRecords > 0
                    ? ` (${waitingFileRecords} ${waitingFileRecords === 1 ? 'file' : 'files'} waiting)`
                    : ''}
            </Button>
          </Stack>
        )}
      </Box>

      {/* Active operations progress (always visible) */}
      {activeOrganizeOp && activeOrganizeOp.status !== 'completed' && (
        <Box sx={{ mb: 1 }}>
          <Stack
            direction="row"
            spacing={1}
            sx={{
              alignItems: 'center',
            }}
          >
            <LinearProgress
              variant="determinate"
              value={
                activeOrganizeOp.total > 0
                  ? (activeOrganizeOp.progress / activeOrganizeOp.total) * 100
                  : 0
              }
              sx={{ flex: 1, height: 6, borderRadius: 1 }}
            />
            <Typography
              variant="caption"
              onClick={() => navigate(activityOpPath(activeOrganizeOp.id))}
              sx={{
                color: 'text.secondary',
                cursor: 'pointer',
                '&:hover': { textDecoration: 'underline' },
                whiteSpace: 'nowrap',
              }}
            >
              Organizing: {activeOrganizeOp.progress}/{activeOrganizeOp.total}
            </Typography>
            <Button size="small" variant="text" onClick={() => handleCancelOp(activeOrganizeOp.id)}>
              Cancel
            </Button>
          </Stack>
        </Box>
      )}
      {activeScanOp && activeScanOp.status !== 'completed' && (
        <Box sx={{ mb: 1 }}>
          <Stack
            direction="row"
            spacing={1}
            sx={{
              alignItems: 'center',
            }}
          >
            <LinearProgress
              variant={activeScanOp.total > 0 ? 'determinate' : 'indeterminate'}
              value={
                activeScanOp.total > 0 ? (activeScanOp.progress / activeScanOp.total) * 100 : 0
              }
              sx={{ flex: 1, height: 6, borderRadius: 1 }}
            />
            <Typography
              variant="caption"
              onClick={() => navigate(activityOpPath(activeScanOp.id))}
              sx={{
                color: 'text.secondary',
                cursor: 'pointer',
                '&:hover': { textDecoration: 'underline' },
                whiteSpace: 'nowrap',
              }}
            >
              {activeScanOp.total > 0
                ? `Scanning: ${activeScanOp.progress}/${activeScanOp.total}`
                : 'Scanning...'}
            </Typography>
            <Button size="small" variant="text" onClick={() => handleCancelOp(activeScanOp.id)}>
              Cancel
            </Button>
          </Stack>
        </Box>
      )}

      {/* Storage info drawer */}
      <Drawer anchor="right" open={storageDrawerOpen} onClose={onStorageDrawerClose}>
        <Box sx={{ width: 360, p: 2 }}>
          <Typography variant="h6" gutterBottom>
            Library Info
          </Typography>
          <Divider sx={{ mb: 2 }} />
          {systemStatus && (
            <>
              <Typography
                variant="subtitle2"
                gutterBottom
                sx={{
                  color: 'text.secondary',
                }}
              >
                Storage
              </Typography>
              <Typography variant="body2">{libraryBookCount} books in Library</Typography>
              <Typography variant="body2">{importBookCount} scanned but not imported</Typography>
              <Typography variant="body2">
                {systemStatus.import_paths?.folder_count || 0} import paths
              </Typography>
              <Typography variant="body2" sx={{ mt: 1 }}>
                {(librarySizeBytes / (1024 * 1024 * 1024)).toFixed(1)} GB Library
              </Typography>
              <Typography variant="body2">
                {(importSizeBytes / (1024 * 1024 * 1024)).toFixed(1)} GB Scanned
              </Typography>
              <Divider sx={{ my: 2 }} />
              <Typography
                variant="subtitle2"
                gutterBottom
                sx={{
                  color: 'text.secondary',
                }}
              >
                Library Path
              </Typography>
              <Typography variant="body2" sx={{ wordBreak: 'break-all' }}>
                {systemStatus.library.path || 'Not configured'}
              </Typography>
            </>
          )}
        </Box>
      </Drawer>
    </>
  );
};
