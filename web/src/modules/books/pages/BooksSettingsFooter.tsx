// file: web/src/modules/books/pages/BooksSettingsFooter.tsx
// guid: d859f684-c38e-419b-b121-c3d8817dda70

// The sticky Export / Import / Reset / Discard / Save bar under the books settings panels.
// It replaces the shell's own Save / Discard bar (settingsSession.Footer), so Discard lives
// here: it reverts unsaved edits to the last loaded or saved config, as ABO's floating bar
// did, and is disabled while nothing is dirty.

import { Box, Button } from '@mui/material';
import { Save as SaveIcon, RestartAlt as RestartAltIcon, Undo as UndoIcon } from '@mui/icons-material';
import { useBooksSettings, useDiscardBooksSettings } from './booksSettingsContext';

export function BooksSettingsFooter() {
  const {
    configLoaded,
    exportInProgress,
    handleExportSettings,
    handleImportClick,
    handleImportFileChange,
    handleReset,
    handleSave,
    hasUnsavedChanges,
    importInProgress,
    importInputRef,
  } = useBooksSettings();
  const discard = useDiscardBooksSettings();

  return (
    <Box
      sx={{
        position: 'sticky',
        bottom: 0,
        p: 2,
        display: 'flex',
        gap: 2,
        justifyContent: 'flex-end',
        borderTop: 1,
        borderColor: 'divider',
        bgcolor: 'background.paper',
        zIndex: 10,
        boxShadow: '0 -2px 8px rgba(0,0,0,0.3)',
      }}
    >
      <input
        type="file"
        accept="application/json"
        ref={importInputRef}
        onChange={handleImportFileChange}
        style={{ display: 'none' }}
      />
      <Button variant="outlined" onClick={handleExportSettings} disabled={exportInProgress}>
        {exportInProgress ? 'Exporting...' : 'Export Settings'}
      </Button>
      <Button variant="outlined" onClick={handleImportClick} disabled={importInProgress}>
        {importInProgress ? 'Importing...' : 'Import Settings'}
      </Button>
      <Button variant="outlined" startIcon={<RestartAltIcon />} onClick={handleReset}>
        Reset to Defaults
      </Button>
      <Button
        variant="outlined"
        startIcon={<UndoIcon />}
        onClick={discard}
        disabled={!hasUnsavedChanges}
      >
        Discard Changes
      </Button>
      <Button
        variant="contained"
        startIcon={<SaveIcon />}
        onClick={handleSave}
        disabled={!configLoaded}
      >
        Save Settings
      </Button>
    </Box>
  );
}
