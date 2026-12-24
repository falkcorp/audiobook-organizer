// file: web/src/components/library/LibraryDialogs.tsx
// guid: d4e5f6a7-b8c9-0123-def0-234567890123
import React from 'react';
import {
  Typography,
  Box,
  Button,
  Stack,
  Alert,
  Dialog,
  DialogTitle,
  DialogContent,
  DialogActions,
  TextField,
  IconButton,
  FormControlLabel,
  Checkbox,
  Collapse,
  LinearProgress,
  CircularProgress,
  List,
  ListItem,
  ListItemText,
  ListItemSecondaryAction,
} from '@mui/material';
import {
  FolderOpen as FolderOpenIcon,
  Delete as DeleteIcon,
  ExpandMore as ExpandMoreIcon,
  Refresh as RefreshIcon,
} from '@mui/icons-material';
import { MetadataEditDialog } from '../audiobooks/MetadataEditDialog';
import { BatchEditDialog } from '../audiobooks/BatchEditDialog';
import { BulkMetadataSearchDialog } from '../audiobooks/BulkMetadataSearchDialog';
import { BulkTagDialog } from '../audiobooks/BulkTagDialog';
import { BulkRatingDialog } from '../audiobooks/BulkRatingDialog';
import { VersionManagement } from '../audiobooks/VersionManagement';
import AddToPlaylistDialog from '../audiobooks/AddToPlaylistDialog';
import { ServerFileBrowser } from '../common/ServerFileBrowser';
import type { PurgeRunController } from '../../hooks/usePurgeRun';
import type { SignInRequiredGate } from '../../hooks/useSignInRequiredForAction';
import { PurgeSoftDeletedDialog } from './PurgeSoftDeletedDialog';
import { MergeKeeperPicker } from './MergeKeeperPicker';
import type { Audiobook } from '../../types';
import * as api from '../../services/api';
import type {
  BulkActionProgress,
  DuplicateAction,
  DuplicateDialogState,
  OrganizeErrorState,
  ImportPath,
} from '../../pages/libraryTypes';
import { getResultLabel } from '../../pages/libraryTypes';

type ToastFn = (message: string, severity?: 'success' | 'error' | 'warning' | 'info') => void;

interface DeleteOptions {
  softDelete: boolean;
  blockHash: boolean;
}

interface LibraryDialogsProps {
  selectedAudiobooks: Audiobook[];
  setSelectedAudiobooks: (books: Audiobook[]) => void;
  selectedHasActive: boolean;
  selectedHasImport: boolean;
  toast: ToastFn;
  loadAudiobooks: () => void;
  refreshTags: () => void;

  // MetadataEditDialog
  editingAudiobook: Audiobook | null;
  setEditingAudiobook: (book: Audiobook | null) => void;
  handleSaveMetadata: (
    audiobook: Audiobook,
    dirtyFields: Set<string>,
    lockChanges: Record<string, boolean>
  ) => Promise<void>;

  // BatchEditDialog
  batchEditOpen: boolean;
  setBatchEditOpen: (open: boolean) => void;
  handleBatchSave: (updates: Partial<Audiobook>) => Promise<void>;

  // BulkTagDialog
  bulkTagDialogOpen: boolean;
  setBulkTagDialogOpen: (open: boolean) => void;
  availableTags: Array<{ tag: string; count: number }>;

  // BulkRatingDialog
  bulkRatingDialogOpen: boolean;
  setBulkRatingDialogOpen: (open: boolean) => void;

  // Merge dialog
  mergeDialogOpen: boolean;
  setMergeDialogOpen: (open: boolean) => void;
  mergePrimaryId: string;
  setMergePrimaryId: (id: string) => void;
  mergeInProgress: boolean;
  /** Set while a running merge or combine covers some of the selected books. */
  bookOpBlockedReason?: string | null;
  handleLinkAsVersions: () => void;
  combineDialogOpen: boolean;
  setCombineDialogOpen: (open: boolean) => void;
  combineInProgress: boolean;
  combineOverrideTitle: string;
  setCombineOverrideTitle: (v: string) => void;
  combineOverrideAuthor: string;
  setCombineOverrideAuthor: (v: string) => void;
  combineOverrideNarrator: string;
  setCombineOverrideNarrator: (v: string) => void;
  handleCombineIntoOneBook: () => void;

  // Batch delete dialog
  batchDeleteDialogOpen: boolean;
  setBatchDeleteDialogOpen: (open: boolean) => void;
  batchDeleteInProgress: boolean;
  handleBatchDelete: () => void;

  // Bulk organize dialog
  bulkOrganizeDialogOpen: boolean;
  handleCancelBulkOrganize: () => void;
  bulkOrganizeProgress: BulkActionProgress | null;
  bulkOrganizeInProgress: boolean;
  handleBulkOrganize: () => void;

  // Bulk write back dialog
  bulkWriteBackDialogOpen: boolean;
  handleCloseBulkWriteBackDialog: () => void;
  /** Renaming files after a write needs library.organize on top of library.edit_metadata; the server refuses the request without it. */
  canOrganize: boolean;
  bulkWriteBackRename: boolean;
  setBulkWriteBackRename: (v: boolean) => void;
  bulkWriteBackForce: boolean;
  setBulkWriteBackForce: (v: boolean) => void;
  bulkWriteBackResult: api.BatchWriteBackResponse | null;
  bulkWriteBackInProgress: boolean;
  handleBulkWriteBack: () => void;

  // Bulk save all dialog
  bulkSaveAllDialogOpen: boolean;
  handleCloseBulkSaveAllDialog: () => void;
  bulkSaveAllEstimate: number | null;
  bulkSaveAllRename: boolean;
  setBulkSaveAllRename: (v: boolean) => void;
  bulkSaveAllStarting: boolean;
  handleBulkSaveAll: () => void;

  // Duplicate dialog
  duplicateDialog: DuplicateDialogState | null;
  handleDuplicateAction: (action: DuplicateAction) => void;

  // Organize error dialog
  bulkOrganizeError: OrganizeErrorState | null;
  handleCloseOrganizeError: () => void;
  handleOrganizeRollback: () => void;

  // Import file dialog
  importFileDialogOpen: boolean;
  setImportFileDialogOpen: (open: boolean) => void;
  importFilePath: string;
  setImportFilePath: (path: string) => void;
  handleAddImportFilePath: () => void;
  importFilePaths: string[];
  handleToggleImportFilePath: (path: string) => void;
  handleRemoveImportFilePath: (path: string) => void;
  importFileOrganize: boolean;
  setImportFileOrganize: (v: boolean) => void;
  importFileInProgress: boolean;
  handleImportFile: () => void;

  // Manual import operation dialog
  manualImportDialogOpen: boolean;
  setManualImportDialogOpen: (open: boolean) => void;
  manualImportPath: string;
  setManualImportPath: (path: string) => void;
  manualImportError: string | null;
  manualImportInProgress: boolean;
  manualImportOp: api.OperationV2 | null;
  handleManualPathImport: () => void;

  // Bulk search dialog
  bulkSearchOpen: boolean;
  setBulkSearchOpen: (open: boolean) => void;

  // Version management
  versionManagingAudiobook: Audiobook | null;
  versionManagementOpen: boolean;
  handleVersionManagementClose: () => void;
  handleVersionUpdate: () => void;

  // Delete dialog
  deleteDialogOpen: boolean;
  handleCloseDeleteDialog: () => void;
  bookPendingDelete: Audiobook | null;
  deleteOptions: DeleteOptions;
  setDeleteOptions: React.Dispatch<React.SetStateAction<DeleteOptions>>;
  deleteInProgress: boolean;
  handleConfirmDelete: () => void;

  // Purge dialog
  purgeDialogOpen: boolean;
  setPurgeDialogOpen: (open: boolean) => void;
  // The purge run is owned by the page (usePurgeRun) so it keeps going, and
  // reports its outcome, when this dialog is closed mid-run.
  purgeRun: PurgeRunController;
  // The owner forgot the records of file removals waiting for a folder: the
  // page refreshes the trash counts behind its "Purge Deleted" button.
  onFileRecordsForgotten: () => void;

  // Add path dialog
  addPathDialogOpen: boolean;
  setAddPathDialogOpen: (open: boolean) => void;
  showServerBrowser: boolean;
  setShowServerBrowser: (v: boolean) => void;
  newImportPath: string;
  setNewImportPath: (path: string) => void;
  handleAddImportPath: () => void;
  /** SEC5-8: under auth-off core refuses the add; the dialog shows the notice and disables Add Path. */
  addPathGate?: SignInRequiredGate;
  handleServerBrowserSelect: (path: string, isDir: boolean) => void;

  // Import paths list
  importPaths: ImportPath[];
  importPathsExpanded: boolean;
  setImportPathsExpanded: (v: boolean) => void;
  scanningAll: boolean;
  handleScanAll: () => void;
  scanningPathId: string | null;
  handleScanImportPath: (id: number) => void;
  removingPathId: string | null;
  handleRemoveImportPath: (id: number) => void;

  // Playlist dialog
  batchPlaylistOpen: boolean;
  setBatchPlaylistOpen: (open: boolean) => void;
}

// The selected books that are not in the trash: the only ones a merge can use.
const liveOnly = (books: Audiobook[]) => books.filter((b) => !b.marked_for_deletion);

const organizeAfterWriteLabel = (canOrganize: boolean) =>
  canOrganize
    ? 'Organize files after write'
    : 'Organize files after write (requires the organize permission)';

export const LibraryDialogs = ({
  selectedAudiobooks,
  setSelectedAudiobooks,
  selectedHasActive,
  selectedHasImport,
  toast,
  loadAudiobooks,
  refreshTags,
  editingAudiobook,
  setEditingAudiobook,
  handleSaveMetadata,
  batchEditOpen,
  setBatchEditOpen,
  handleBatchSave,
  bulkTagDialogOpen,
  setBulkTagDialogOpen,
  availableTags,
  bulkRatingDialogOpen,
  setBulkRatingDialogOpen,
  mergeDialogOpen,
  setMergeDialogOpen,
  mergePrimaryId,
  setMergePrimaryId,
  mergeInProgress,
  bookOpBlockedReason = null,
  handleLinkAsVersions,
  combineDialogOpen,
  setCombineDialogOpen,
  combineInProgress,
  combineOverrideTitle,
  setCombineOverrideTitle,
  combineOverrideAuthor,
  setCombineOverrideAuthor,
  combineOverrideNarrator,
  setCombineOverrideNarrator,
  handleCombineIntoOneBook,
  batchDeleteDialogOpen,
  setBatchDeleteDialogOpen,
  batchDeleteInProgress,
  handleBatchDelete,
  bulkOrganizeDialogOpen,
  handleCancelBulkOrganize,
  bulkOrganizeProgress,
  bulkOrganizeInProgress,
  handleBulkOrganize,
  bulkWriteBackDialogOpen,
  handleCloseBulkWriteBackDialog,
  canOrganize,
  bulkWriteBackRename,
  setBulkWriteBackRename,
  bulkWriteBackForce,
  setBulkWriteBackForce,
  bulkWriteBackResult,
  bulkWriteBackInProgress,
  handleBulkWriteBack,
  bulkSaveAllDialogOpen,
  handleCloseBulkSaveAllDialog,
  bulkSaveAllEstimate,
  bulkSaveAllRename,
  setBulkSaveAllRename,
  bulkSaveAllStarting,
  handleBulkSaveAll,
  duplicateDialog,
  handleDuplicateAction,
  bulkOrganizeError,
  handleCloseOrganizeError,
  handleOrganizeRollback,
  importFileDialogOpen,
  setImportFileDialogOpen,
  importFilePath,
  setImportFilePath,
  handleAddImportFilePath,
  importFilePaths,
  handleToggleImportFilePath,
  handleRemoveImportFilePath,
  importFileOrganize,
  setImportFileOrganize,
  importFileInProgress,
  handleImportFile,
  manualImportDialogOpen,
  setManualImportDialogOpen,
  manualImportPath,
  setManualImportPath,
  manualImportError,
  manualImportInProgress,
  manualImportOp,
  handleManualPathImport,
  bulkSearchOpen,
  setBulkSearchOpen,
  versionManagingAudiobook,
  versionManagementOpen,
  handleVersionManagementClose,
  handleVersionUpdate,
  deleteDialogOpen,
  handleCloseDeleteDialog,
  bookPendingDelete,
  deleteOptions,
  setDeleteOptions,
  deleteInProgress,
  handleConfirmDelete,
  purgeDialogOpen,
  setPurgeDialogOpen,
  purgeRun,
  onFileRecordsForgotten,
  addPathDialogOpen,
  setAddPathDialogOpen,
  showServerBrowser,
  setShowServerBrowser,
  newImportPath,
  setNewImportPath,
  handleAddImportPath,
  addPathGate,
  handleServerBrowserSelect,
  importPaths,
  importPathsExpanded,
  setImportPathsExpanded,
  scanningAll,
  handleScanAll,
  scanningPathId,
  handleScanImportPath,
  removingPathId,
  handleRemoveImportPath,
  batchPlaylistOpen,
  setBatchPlaylistOpen,
}: LibraryDialogsProps) => (
  <>
    <MetadataEditDialog
      open={!!editingAudiobook}
      audiobook={editingAudiobook}
      onClose={() => setEditingAudiobook(null)}
      onSave={handleSaveMetadata}
    />

    <BatchEditDialog
      open={batchEditOpen}
      audiobooks={selectedAudiobooks}
      onClose={() => setBatchEditOpen(false)}
      onSave={handleBatchSave}
      onSavePerBook={async (bookId, updates) => {
        await api.updateBook(bookId, updates as Record<string, unknown> & Partial<api.Book>);
      }}
    />

    <BulkTagDialog
      open={bulkTagDialogOpen}
      onClose={() => setBulkTagDialogOpen(false)}
      bookIds={selectedAudiobooks.map((b) => b.id)}
      allTags={availableTags.map((t) => t.tag)}
      onComplete={() => {
        refreshTags();
        loadAudiobooks();
      }}
    />

    <BulkRatingDialog
      open={bulkRatingDialogOpen}
      onClose={() => setBulkRatingDialogOpen(false)}
      bookIds={selectedAudiobooks.map((b) => b.id)}
      onComplete={() => loadAudiobooks()}
    />

    <Dialog
      open={mergeDialogOpen}
      onClose={() => setMergeDialogOpen(false)}
      maxWidth="sm"
      fullWidth
    >
      <DialogTitle>Link as Versions</DialogTitle>
      <DialogContent>
        <Typography variant="body2" gutterBottom>
          Link {liveOnly(selectedAudiobooks).length} copies of one book. Pick the one to list; the
          others stay in your library as its versions:
        </Typography>
        {liveOnly(selectedAudiobooks).length < selectedAudiobooks.length && (
          <Alert severity="warning" sx={{ mb: 1 }} data-testid="merge-trashed-excluded">
            {selectedAudiobooks.length - liveOnly(selectedAudiobooks).length} selected{' '}
            {selectedAudiobooks.length - liveOnly(selectedAudiobooks).length === 1
              ? 'book is'
              : 'books are'}{' '}
            in the trash and will not be linked.
          </Alert>
        )}
        {bookOpBlockedReason && (
          <Alert severity="info" sx={{ mb: 1 }} data-testid="merge-in-flight">
            {bookOpBlockedReason}
          </Alert>
        )}
        <Box sx={{ mt: 1 }}>
          <MergeKeeperPicker
            books={liveOnly(selectedAudiobooks)}
            keepId={mergePrimaryId}
            onChange={setMergePrimaryId}
          />
        </Box>
      </DialogContent>
      <DialogActions>
        <Button onClick={() => setMergeDialogOpen(false)} disabled={mergeInProgress}>
          Cancel
        </Button>
        <Button
          variant="contained"
          onClick={handleLinkAsVersions}
          disabled={
            mergeInProgress ||
            bookOpBlockedReason !== null ||
            liveOnly(selectedAudiobooks).length < 2 ||
            !liveOnly(selectedAudiobooks).some((b) => b.id === mergePrimaryId)
          }
        >
          {mergeInProgress ? 'Linking...' : 'Link'}
        </Button>
      </DialogActions>
    </Dialog>

    <Dialog
      open={combineDialogOpen}
      onClose={() => setCombineDialogOpen(false)}
      maxWidth="sm"
      fullWidth
    >
      <DialogTitle>Combine into One Book</DialogTitle>
      <DialogContent>
        <Typography variant="body2" gutterBottom>
          Combine {selectedAudiobooks.length} books into a single multi-file book. Pick which book
          to keep as the survivor — its metadata is kept and all other files move onto it:
        </Typography>
        <Box sx={{ mt: 1 }}>
          {selectedAudiobooks.map((book) => (
            <FormControlLabel
              key={book.id}
              control={
                <Checkbox
                  checked={mergePrimaryId === book.id}
                  onChange={() => setMergePrimaryId(book.id)}
                />
              }
              label={
                <Typography variant="body2">
                  <strong>{book.title}</strong>
                  {book.author ? ` by ${book.author}` : ''}
                  {book.file_path ? ` (${book.file_path.split('/').pop()})` : ''}
                </Typography>
              }
            />
          ))}
        </Box>
        {bookOpBlockedReason && (
          <Alert severity="info" sx={{ mt: 1 }} data-testid="combine-in-flight">
            {bookOpBlockedReason}
          </Alert>
        )}
        <Alert severity="warning" sx={{ mt: 1 }}>
          The other {Math.max(selectedAudiobooks.length - 1, 0)} entries will be deleted and their
          files attached to the survivor. Unlike &quot;Link as Versions&quot;, this produces ONE
          book, not a version group. Files stay in place on disk.
        </Alert>
        <Typography variant="body2" sx={{ mt: 2, mb: 0.5, color: 'text.secondary' }}>
          Override metadata (optional — leave blank to keep the survivor&apos;s existing values):
        </Typography>
        <Stack spacing={1.5}>
          <TextField
            label="Title"
            size="small"
            fullWidth
            value={combineOverrideTitle}
            onChange={(e) => setCombineOverrideTitle(e.target.value)}
            placeholder="e.g. Salem's Lot"
          />
          <TextField
            label="Author"
            size="small"
            fullWidth
            value={combineOverrideAuthor}
            onChange={(e) => setCombineOverrideAuthor(e.target.value)}
            placeholder="e.g. Stephen King"
          />
          <TextField
            label="Narrator"
            size="small"
            fullWidth
            value={combineOverrideNarrator}
            onChange={(e) => setCombineOverrideNarrator(e.target.value)}
            placeholder="e.g. Ron McClarty"
          />
        </Stack>
      </DialogContent>
      <DialogActions>
        <Button onClick={() => setCombineDialogOpen(false)} disabled={combineInProgress}>
          Cancel
        </Button>
        <Button
          variant="contained"
          onClick={handleCombineIntoOneBook}
          disabled={combineInProgress || bookOpBlockedReason !== null || !mergePrimaryId}
        >
          {combineInProgress ? 'Combining...' : 'Combine'}
        </Button>
      </DialogActions>
    </Dialog>

    <Dialog open={batchDeleteDialogOpen} onClose={() => setBatchDeleteDialogOpen(false)}>
      <DialogTitle>Move Selected Books to the Trash</DialogTitle>
      <DialogContent>
        <Typography variant="body1" gutterBottom>
          {/* Books already in the trash are skipped, so they are not counted. */}
          Move {selectedAudiobooks.filter((b) => !b.marked_for_deletion).length} selected book(s) to
          the trash?
        </Typography>
        <Alert severity="warning">
          Their files stay on disk. The books leave the library and can be restored from Soft-Deleted
          Books at the bottom of this page.
        </Alert>
      </DialogContent>
      <DialogActions>
        <Button onClick={() => setBatchDeleteDialogOpen(false)} disabled={batchDeleteInProgress}>
          Cancel
        </Button>
        <Button
          variant="contained"
          color="secondary"
          onClick={handleBatchDelete}
          disabled={batchDeleteInProgress}
        >
          {batchDeleteInProgress ? 'Moving...' : 'Move to Trash'}
        </Button>
      </DialogActions>
    </Dialog>

    <Dialog open={bulkOrganizeDialogOpen} onClose={handleCancelBulkOrganize}>
      <DialogTitle>Organize Selected Audiobooks</DialogTitle>
      <DialogContent>
        <Typography variant="body1" gutterBottom>
          Organize {selectedAudiobooks.length} selected books.
        </Typography>
        {bulkOrganizeProgress && (
          <Box sx={{ mt: 2 }}>
            <Typography variant="body2" gutterBottom>
              Organized {bulkOrganizeProgress.completed} of {bulkOrganizeProgress.total}
            </Typography>
            <LinearProgress
              variant="determinate"
              value={
                bulkOrganizeProgress.total > 0
                  ? (bulkOrganizeProgress.completed / bulkOrganizeProgress.total) * 100
                  : 0
              }
            />
            {bulkOrganizeProgress.results.length > 0 && (
              <List dense sx={{ mt: 2 }}>
                {bulkOrganizeProgress.results.map((result) => (
                  <ListItem key={result.book_id}>
                    <ListItemText
                      primary={result.title || result.book_id}
                      secondary={getResultLabel(result)}
                    />
                  </ListItem>
                ))}
              </List>
            )}
          </Box>
        )}
      </DialogContent>
      <DialogActions>
        <Button onClick={handleCancelBulkOrganize}>
          {bulkOrganizeInProgress ? 'Cancel' : 'Close'}
        </Button>
        <Button
          variant="contained"
          onClick={handleBulkOrganize}
          disabled={bulkOrganizeInProgress || !selectedHasImport}
        >
          {bulkOrganizeInProgress ? 'Organizing\u2026' : 'Organize Selected'}
        </Button>
      </DialogActions>
    </Dialog>

    <Dialog open={bulkWriteBackDialogOpen} onClose={handleCloseBulkWriteBackDialog}>
      <DialogTitle>Save Selected to Files</DialogTitle>
      <DialogContent>
        <Typography variant="body1" gutterBottom>
          Write current database metadata to {selectedAudiobooks.length} selected books.
        </Typography>
        <FormControlLabel
          control={
            <Checkbox
              checked={bulkWriteBackRename && canOrganize}
              onChange={(event) => setBulkWriteBackRename(event.target.checked)}
              disabled={bulkWriteBackInProgress || !canOrganize}
            />
          }
          label={organizeAfterWriteLabel(canOrganize)}
        />
        <FormControlLabel
          control={
            <Checkbox
              checked={bulkWriteBackForce}
              onChange={(event) => setBulkWriteBackForce(event.target.checked)}
              disabled={bulkWriteBackInProgress}
            />
          }
          label="Force rewrite (skip change detection)"
        />
        {bulkWriteBackResult && (
          <Box sx={{ mt: 2 }}>
            <Alert
              severity={(bulkWriteBackResult.failed ?? 0) > 0 ? 'warning' : 'success'}
              sx={{ mb: 2 }}
            >
              Wrote {bulkWriteBackResult.written ?? 0} books to files, updated{' '}
              {bulkWriteBackResult.written_files ?? 0} file
              {(bulkWriteBackResult.written_files ?? 0) === 1 ? '' : 's'}
              {(bulkWriteBackResult.renamed ?? 0) > 0
                ? `, renamed ${bulkWriteBackResult.renamed}`
                : ''}
              {(bulkWriteBackResult.failed ?? 0) > 0
                ? `, ${bulkWriteBackResult.failed} failed`
                : ''}
              .
            </Alert>
            {(bulkWriteBackResult.errors ?? []).length > 0 && (
              <List dense>
                {(bulkWriteBackResult.errors ?? []).map((error) => (
                  <ListItem key={`${error.book_id}-${error.error}`}>
                    <ListItemText primary={error.book_id} secondary={error.error} />
                  </ListItem>
                ))}
              </List>
            )}
          </Box>
        )}
      </DialogContent>
      <DialogActions>
        <Button onClick={handleCloseBulkWriteBackDialog} disabled={bulkWriteBackInProgress}>
          Close
        </Button>
        <Button
          variant="contained"
          onClick={handleBulkWriteBack}
          disabled={bulkWriteBackInProgress || !selectedHasActive}
        >
          {bulkWriteBackInProgress ? 'Saving\u2026' : 'Save to Files'}
        </Button>
      </DialogActions>
    </Dialog>

    <Dialog open={bulkSaveAllDialogOpen} onClose={handleCloseBulkSaveAllDialog}>
      <DialogTitle>Save All to Files</DialogTitle>
      <DialogContent>
        <Typography variant="body1" gutterBottom>
          This will write metadata tags and rename files for all organized and imported books in
          your library.
        </Typography>
        {bulkSaveAllEstimate !== null ? (
          <Alert severity="info" sx={{ mb: 2 }}>
            {bulkSaveAllEstimate} book{bulkSaveAllEstimate === 1 ? '' : 's'} will be processed.
            Books in protected paths will be skipped.
          </Alert>
        ) : (
          <Box sx={{ display: 'flex', justifyContent: 'center', my: 2 }}>
            <CircularProgress size={24} />
          </Box>
        )}
        <FormControlLabel
          control={
            <Checkbox
              checked={bulkSaveAllRename && canOrganize}
              onChange={(event) => setBulkSaveAllRename(event.target.checked)}
              disabled={bulkSaveAllStarting || !canOrganize}
            />
          }
          label={organizeAfterWriteLabel(canOrganize)}
        />
      </DialogContent>
      <DialogActions>
        <Button onClick={handleCloseBulkSaveAllDialog} disabled={bulkSaveAllStarting}>
          Cancel
        </Button>
        <Button
          variant="contained"
          onClick={handleBulkSaveAll}
          disabled={
            bulkSaveAllStarting || bulkSaveAllEstimate === null || bulkSaveAllEstimate === 0
          }
        >
          {bulkSaveAllStarting ? 'Starting...' : 'Save All to Files'}
        </Button>
      </DialogActions>
    </Dialog>

    <Dialog open={Boolean(duplicateDialog)} onClose={() => handleDuplicateAction('skip')}>
      <DialogTitle>Duplicate File Detected</DialogTitle>
      <DialogContent>
        <Typography variant="body2" gutterBottom>
          The file for <strong>{duplicateDialog?.duplicate.title || 'this audiobook'}</strong>{' '}
          matches an existing audiobook.
        </Typography>
        <Typography
          variant="body2"
          sx={{
            color: 'text.secondary',
          }}
        >
          Existing: {duplicateDialog?.existing.title || 'Unknown audiobook'}
        </Typography>
      </DialogContent>
      <DialogActions>
        <Button onClick={() => handleDuplicateAction('skip')}>Skip</Button>
        <Button onClick={() => handleDuplicateAction('link')}>Link as Version</Button>
        <Button
          color="warning"
          variant="contained"
          onClick={() => handleDuplicateAction('replace')}
        >
          Replace
        </Button>
      </DialogActions>
    </Dialog>

    <Dialog open={Boolean(bulkOrganizeError)} onClose={handleCloseOrganizeError}>
      <DialogTitle>Organize Error</DialogTitle>
      <DialogContent>
        <Typography variant="body2" gutterBottom>
          {bulkOrganizeError?.message || 'Organize operation failed.'}
        </Typography>
      </DialogContent>
      <DialogActions>
        <Button onClick={handleCloseOrganizeError}>Close</Button>
        <Button color="warning" variant="contained" onClick={handleOrganizeRollback}>
          Rollback
        </Button>
      </DialogActions>
    </Dialog>

    <Dialog
      open={importFileDialogOpen}
      onClose={() => setImportFileDialogOpen(false)}
      maxWidth="md"
      fullWidth
    >
      <DialogTitle>Import Audiobook File</DialogTitle>
      <DialogContent>
        <Alert severity="info" sx={{ mb: 2 }}>
          Select a file on the server to import into the library. Use the organize toggle to
          immediately move it into the library layout.
        </Alert>
        <Stack direction={{ xs: 'column', sm: 'row' }} spacing={2} sx={{ mb: 2 }}>
          <TextField
            fullWidth
            label="Import file path"
            value={importFilePath}
            onChange={(e) => setImportFilePath(e.target.value)}
            placeholder="/path/to/audiobook.m4b"
          />
          <Button
            variant="outlined"
            onClick={handleAddImportFilePath}
            disabled={!importFilePath.trim()}
            sx={{ minWidth: 140 }}
          >
            Add to list
          </Button>
        </Stack>
        <ServerFileBrowser
          initialPath="/"
          showFiles
          allowDirSelect={false}
          allowFileSelect
          onSelect={(path, isDir) => {
            if (!isDir) {
              handleToggleImportFilePath(path);
            }
          }}
        />
        <Typography
          variant="caption"
          sx={{
            color: 'text.secondary',
            display: 'block',
            mt: 1,
          }}
        >
          Click files to add or remove them from the import list.
        </Typography>
        {importFilePaths.length > 0 && (
          <Box sx={{ mt: 2 }}>
            <Typography variant="subtitle2" gutterBottom>
              Selected Files ({importFilePaths.length}):
            </Typography>
            <List dense>
              {importFilePaths.map((path) => (
                <ListItem key={path}>
                  <ListItemText primary={path} />
                  <ListItemSecondaryAction>
                    <IconButton
                      edge="end"
                      aria-label="remove"
                      onClick={() => handleRemoveImportFilePath(path)}
                    >
                      <DeleteIcon />
                    </IconButton>
                  </ListItemSecondaryAction>
                </ListItem>
              ))}
            </List>
          </Box>
        )}
        <FormControlLabel
          control={
            <Checkbox
              checked={importFileOrganize}
              onChange={(e) => setImportFileOrganize(e.target.checked)}
            />
          }
          label="Organize into library after import"
        />
      </DialogContent>
      <DialogActions>
        <Button onClick={() => setImportFileDialogOpen(false)} disabled={importFileInProgress}>
          Cancel
        </Button>
        <Button
          variant="contained"
          onClick={handleImportFile}
          disabled={
            importFileInProgress || (!importFilePath.trim() && importFilePaths.length === 0)
          }
        >
          {importFileInProgress ? 'Importing\u2026' : 'Import'}
        </Button>
      </DialogActions>
    </Dialog>

    <Dialog
      open={manualImportDialogOpen}
      onClose={() => {
        if (!manualImportInProgress) {
          setManualImportDialogOpen(false);
        }
      }}
      maxWidth="sm"
      fullWidth
    >
      <DialogTitle>Manual import</DialogTitle>
      <DialogContent>
        <TextField
          fullWidth
          autoFocus
          margin="dense"
          label="Absolute path"
          value={manualImportPath}
          onChange={(e) => setManualImportPath(e.target.value)}
          placeholder="/path/to/audiobook-or-folder"
          error={Boolean(manualImportError)}
          helperText={
            manualImportError || 'Import one server path using the library.import operation.'
          }
          disabled={manualImportInProgress}
        />
        {manualImportInProgress && (
          <Box sx={{ mt: 2 }}>
            <Stack
              direction="row"
              spacing={1}
              sx={{
                alignItems: 'center',
                mb: 1,
              }}
            >
              <CircularProgress size={18} />
              <Typography
                variant="body2"
                sx={{
                  color: 'text.secondary',
                }}
              >
                {manualImportOp?.progress_message ||
                  manualImportOp?.current_phase ||
                  'Waiting for progress...'}
              </Typography>
            </Stack>
            <LinearProgress
              variant={(manualImportOp?.progress_total ?? 0) > 0 ? 'determinate' : 'indeterminate'}
              value={
                (manualImportOp?.progress_total ?? 0) > 0
                  ? Math.round(
                      ((manualImportOp?.progress_current ?? 0) /
                        (manualImportOp?.progress_total ?? 1)) *
                        100
                    )
                  : 0
              }
            />
            {(manualImportOp?.progress_total ?? 0) > 0 && (
              <Typography
                variant="caption"
                sx={{
                  color: 'text.secondary',
                  mt: 0.5,
                  display: 'block',
                }}
              >
                {Math.round(
                  ((manualImportOp?.progress_current ?? 0) /
                    (manualImportOp?.progress_total ?? 1)) *
                    100
                )}
                % ({manualImportOp?.progress_current ?? 0}/{manualImportOp?.progress_total ?? 0})
              </Typography>
            )}
          </Box>
        )}
      </DialogContent>
      <DialogActions>
        <Button onClick={() => setManualImportDialogOpen(false)} disabled={manualImportInProgress}>
          Cancel
        </Button>
        <Button
          variant="contained"
          onClick={handleManualPathImport}
          disabled={manualImportInProgress || !manualImportPath.trim()}
        >
          {manualImportInProgress ? 'Importing...' : 'Start import'}
        </Button>
      </DialogActions>
    </Dialog>

    <BulkMetadataSearchDialog
      open={bulkSearchOpen}
      books={selectedAudiobooks}
      onClose={() => setBulkSearchOpen(false)}
      onComplete={() => {
        loadAudiobooks();
        setSelectedAudiobooks([]);
      }}
      // Late writes from a closed session: reload only. The selection may
      // already belong to a new session and must not be cleared.
      onLibraryChanged={() => loadAudiobooks()}
      toast={toast}
    />

    <VersionManagement
      audiobookId={versionManagingAudiobook?.id || ''}
      open={versionManagementOpen}
      onClose={handleVersionManagementClose}
      onUpdate={handleVersionUpdate}
    />

    <Dialog open={deleteDialogOpen} onClose={handleCloseDeleteDialog}>
      <DialogTitle>Delete Audiobook</DialogTitle>
      <DialogContent>
        <Typography variant="body1" gutterBottom>
          {bookPendingDelete
            ? `Are you sure you want to delete "${bookPendingDelete.title}"?`
            : 'Are you sure you want to delete this audiobook?'}
        </Typography>
        <FormControlLabel
          control={
            <Checkbox
              checked={deleteOptions.softDelete}
              onChange={(e) =>
                setDeleteOptions((prev) => ({
                  ...prev,
                  softDelete: e.target.checked,
                }))
              }
            />
          }
          label="Soft delete (hide from library, keep for purge)"
        />
        <FormControlLabel
          control={
            <Checkbox
              checked={deleteOptions.blockHash}
              onChange={(e) =>
                setDeleteOptions((prev) => ({
                  ...prev,
                  blockHash: e.target.checked,
                }))
              }
            />
          }
          label="Prevent reimporting this file (block hash)"
        />
        <Alert severity="warning" sx={{ mt: 2 }}>
          Soft deleting keeps the record for auditing and purging. Use purge to permanently remove
          it later.
        </Alert>
      </DialogContent>
      <DialogActions>
        <Button onClick={handleCloseDeleteDialog}>Cancel</Button>
        <Button
          onClick={handleConfirmDelete}
          color="error"
          variant="contained"
          disabled={deleteInProgress}
        >
          {deleteInProgress ? 'Deleting...' : deleteOptions.softDelete ? 'Soft Delete' : 'Delete'}
        </Button>
      </DialogActions>
    </Dialog>

    <PurgeSoftDeletedDialog
      open={purgeDialogOpen}
      onClose={() => setPurgeDialogOpen(false)}
      run={purgeRun}
      onFileRecordsForgotten={onFileRecordsForgotten}
    />

    {/* Import Path Management Dialog */}
    <Dialog
      open={addPathDialogOpen}
      onClose={() => setAddPathDialogOpen(false)}
      maxWidth="md"
      fullWidth
    >
      <DialogTitle>Add Import Folder (Watch Location)</DialogTitle>
      <DialogContent>
        {addPathGate?.notice && <Box sx={{ mb: 2 }}>{addPathGate.notice}</Box>}
        <Alert severity="info" sx={{ mb: 2 }}>
          <strong>Import folders</strong> are watch locations where the scanner looks for new
          audiobooks. Files discovered here will be copied and organized into your main library path
          (configured in Settings).
        </Alert>

        {!showServerBrowser ? (
          <Box>
            <TextField
              autoFocus
              fullWidth
              label="Import Path"
              value={newImportPath}
              onChange={(e) => setNewImportPath(e.target.value)}
              placeholder="/path/to/downloads"
              sx={{ mt: 1 }}
            />
            <Button
              startIcon={<FolderOpenIcon />}
              onClick={() => setShowServerBrowser(true)}
              sx={{ mt: 2 }}
            >
              Browse Server Filesystem
            </Button>
          </Box>
        ) : (
          <Box>
            <Button onClick={() => setShowServerBrowser(false)} sx={{ mb: 2 }}>
              \u2190 Back to Manual Entry
            </Button>
            <ServerFileBrowser
              initialPath={newImportPath || '/'}
              onSelect={handleServerBrowserSelect}
              showFiles={false}
              allowDirSelect={true}
              allowFileSelect={false}
            />
            {newImportPath && (
              <Alert severity="success" sx={{ mt: 2 }}>
                <Typography variant="body2">
                  <strong>Selected:</strong> {newImportPath}
                </Typography>
              </Alert>
            )}
          </Box>
        )}
      </DialogContent>
      <DialogActions>
        <Button
          onClick={() => {
            setAddPathDialogOpen(false);
            setShowServerBrowser(false);
          }}
        >
          Cancel
        </Button>
        <Button
          onClick={handleAddImportPath}
          variant="contained"
          disabled={!newImportPath.trim() || Boolean(addPathGate?.blocked)}
        >
          Add Path
        </Button>
      </DialogActions>
    </Dialog>

    {/* Import Paths List */}
    {importPaths.length > 0 && (
      <Box sx={{ mt: 2 }}>
        <Box
          sx={{
            p: 2,
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'space-between',
            cursor: 'pointer',
            bgcolor: 'background.paper',
            borderRadius: 1,
          }}
          onClick={() => setImportPathsExpanded(!importPathsExpanded)}
        >
          <Typography variant="h6">Import Paths ({importPaths.length})</Typography>
          <Stack
            direction="row"
            spacing={1}
            sx={{
              alignItems: 'center',
            }}
          >
            <Button
              size="small"
              variant="outlined"
              startIcon={scanningAll ? <CircularProgress size={16} /> : undefined}
              onClick={(e) => {
                e.stopPropagation();
                handleScanAll();
              }}
              disabled={
                scanningAll ||
                importPaths.length === 0 ||
                importPaths.some((p) => p.status === 'scanning')
              }
            >
              {scanningAll ? 'Scanning...' : 'Scan All'}
            </Button>
            <IconButton
              size="small"
              onClick={(e) => {
                e.stopPropagation();
                setImportPathsExpanded(!importPathsExpanded);
              }}
            >
              <ExpandMoreIcon
                sx={[
                  {
                    transition: 'transform 0.3s',
                  },
                  importPathsExpanded
                    ? {
                        transform: 'rotate(180deg)',
                      }
                    : {
                        transform: 'rotate(0deg)',
                      },
                ]}
              />
            </IconButton>
          </Stack>
        </Box>
        <Collapse in={importPathsExpanded}>
          <List>
            {importPaths.map((path) => (
              <ListItem key={path.id}>
                <ListItemText
                  primary={path.path}
                  secondary={
                    path.status === 'scanning' ? 'Scanning...' : `${path.book_count} books found`
                  }
                />
                <ListItemSecondaryAction>
                  <IconButton
                    edge="end"
                    onClick={() => handleScanImportPath(path.id)}
                    disabled={path.status === 'scanning' || scanningPathId === path.id.toString()}
                    sx={{ mr: 1 }}
                  >
                    {scanningPathId === path.id.toString() ? (
                      <CircularProgress size={20} />
                    ) : (
                      <RefreshIcon />
                    )}
                  </IconButton>
                  <IconButton
                    edge="end"
                    onClick={() => handleRemoveImportPath(path.id)}
                    disabled={removingPathId === path.id.toString()}
                  >
                    {removingPathId === path.id.toString() ? (
                      <CircularProgress size={20} />
                    ) : (
                      <DeleteIcon />
                    )}
                  </IconButton>
                </ListItemSecondaryAction>
              </ListItem>
            ))}
          </List>
        </Collapse>
      </Box>
    )}

    <AddToPlaylistDialog
      open={batchPlaylistOpen}
      onClose={() => setBatchPlaylistOpen(false)}
      bookIds={selectedAudiobooks.map((b) => b.id)}
    />
  </>
);
