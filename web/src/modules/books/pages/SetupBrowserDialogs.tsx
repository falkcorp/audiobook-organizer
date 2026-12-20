// file: web/src/modules/books/pages/SetupBrowserDialogs.tsx
// guid: 25f4b9e7-3e42-4275-a8a5-bf53acb4f87e

// F9-04 slice 5: folder browsers for the library and import steps.

import {
  Dialog,
  DialogTitle,
  DialogContent,
  DialogActions,
  Button,
  Typography,
  Alert,
} from '@mui/material';
import { ServerFileBrowser } from '../../../components/common/ServerFileBrowser';
import { useBooksSetup } from './booksSetupContext';

export function SetupBrowserDialogs() {
  const {
    libraryPath,
    homePath,
    libraryPathSelection,
    showLibraryBrowser,
    setShowLibraryBrowser,
    importFolderSelection,
    showImportBrowser,
    setShowImportBrowser,
    handleLibraryPathSelect,
    handleConfirmLibraryPath,
    handleImportFolderSelect,
    handleConfirmImportFolder,
  } = useBooksSetup();
  return (
    <>
    {/* Library Path Browser Dialog */}
    <Dialog
      open={showLibraryBrowser}
      onClose={() => setShowLibraryBrowser(false)}
      maxWidth="md"
      fullWidth
    >
      <DialogTitle>Select Library Path</DialogTitle>
      <DialogContent>
        <ServerFileBrowser
          onSelect={handleLibraryPathSelect}
          initialPath={libraryPathSelection || libraryPath || homePath || '/'}
          showFiles={false}
          allowDirSelect
          allowFileSelect={false}
        />
        {libraryPathSelection && (
          <Alert severity="info" sx={{ mt: 2 }}>
            <Typography variant="body2">
              <strong>Selected:</strong> {libraryPathSelection}
            </Typography>
          </Alert>
        )}
      </DialogContent>
      <DialogActions>
        <Button onClick={() => setShowLibraryBrowser(false)}>Cancel</Button>
        <Button
          variant="contained"
          onClick={handleConfirmLibraryPath}
          disabled={!(libraryPathSelection || '').trim()}
        >
          Select Folder
        </Button>
      </DialogActions>
    </Dialog>

    {/* Import Folder Browser Dialog */}
    <Dialog
      open={showImportBrowser}
      onClose={() => setShowImportBrowser(false)}
      maxWidth="md"
      fullWidth
    >
      <DialogTitle>Select Import Folder</DialogTitle>
      <DialogContent>
        <ServerFileBrowser
          onSelect={handleImportFolderSelect}
          initialPath={importFolderSelection || homePath || '/'}
          showFiles={false}
          allowDirSelect
          allowFileSelect={false}
        />
        {importFolderSelection && (
          <Alert severity="info" sx={{ mt: 2 }}>
            <Typography variant="body2">
              <strong>Selected:</strong> {importFolderSelection}
            </Typography>
          </Alert>
        )}
      </DialogContent>
      <DialogActions>
        <Button onClick={() => setShowImportBrowser(false)}>Cancel</Button>
        <Button
          variant="contained"
          onClick={handleConfirmImportFolder}
          disabled={!(importFolderSelection || '').trim()}
        >
          Add Folder
        </Button>
      </DialogActions>
    </Dialog>
    </>
  );
}
