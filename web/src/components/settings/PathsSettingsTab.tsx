// file: web/src/components/settings/PathsSettingsTab.tsx
// guid: 8c9d7e6f-5a4b-3c2d-1e0f-9a8b7c6d5e4f

import { Dispatch, SetStateAction } from 'react';
import {
  Box,
  Typography,
  TextField,
  Button,
  Grid,
  Alert,
  Divider,
  Paper,
  InputAdornment,
  IconButton,
  List,
  ListItem,
  ListItemIcon,
  ListItemText,
  Stack,
} from '@mui/material';
import {
  FolderOpen as FolderOpenIcon,
  Folder as FolderIcon,
  Add as AddIcon,
  Delete as DeleteIcon,
} from '@mui/icons-material';
import * as api from '../../services/api';
import DelugeSettingsTab from './DelugeSettingsTab';
import { describeLock } from '@mediacore/api-client';
// Imported, not redeclared: a local copy of the status union silently rendered
// any status it lacked (such as `interrupted`) as the folder's book count.
import type { ScanStatus } from '../../hooks/useSettingsHandlers';

interface PathsSettingsTabProps {
  settings: any;
  setSettings: Dispatch<SetStateAction<any>>;
  libraryPathError: string | null;
  handleChange: (field: string, value: string | boolean | number | string[]) => void;
  handleBrowseLibraryPath: () => void;
  importPaths: api.ImportPath[];
  skippedDirtyFolders: number;
  scanStatuses: Record<number, ScanStatus>;
  handleViewScanErrors: (folder: api.ImportPath, status: ScanStatus) => void;
  handleRequestCancelScan: (folder: api.ImportPath) => void;
  handleScanImportFolder: (folder: api.ImportPath) => void;
  handleRemoveImportFolder: (id: number) => void;
  setAddFolderDialogOpen: (value: boolean) => void;
  /**
   * Config keys the server's environment is forcing. A key listed here cannot be
   * changed from here: the environment's value is re-applied over the saved one
   * on every boot, so the control is disabled rather than allowed to accept an
   * edit that would be silently discarded.
   */
  envLocked: string[];
  /**
   * The same keys as `envLocked`, mapped to what is locking each one: an
   * environment variable name, a command-line flag, or the config file. Used for
   * the copy that tells the operator where to go and change it.
   */
  settingLocks: Record<string, string>;
}

export function PathsSettingsTab(props: PathsSettingsTabProps) {
  const dbPathIsLocked = props.envLocked.includes('database_path');
  const dbPathLockedBy = describeLock(props.settingLocks.database_path);

  return (
    <Grid container spacing={3}>
      <Grid size={12}>
        <Typography variant="h6" gutterBottom>
          Path Settings
        </Typography>
        <Divider sx={{ mb: 2 }} />
      </Grid>

      {props.skippedDirtyFolders > 0 && (
        <Grid size={12}>
          <Alert severity="warning">
            The last incremental scan skipped {props.skippedDirtyFolders} missing or empty book
            {props.skippedDirtyFolders === 1 ? ' folder' : ' folders'}. Check that your library
            drives are connected. Restored folders will be retried on the next incremental scan.
          </Alert>
        </Grid>
      )}

      {/* Library Path Section */}
      <Grid size={12}>
        <Typography variant="subtitle1" gutterBottom sx={{ mt: 2, fontWeight: 600 }}>
          Library Path
        </Typography>
        <TextField
          fullWidth
          label="Library Path"
          value={props.settings.libraryPath}
          onChange={(e) => props.handleChange('libraryPath', e.target.value)}
          error={Boolean(props.libraryPathError)}
          helperText={
            props.libraryPathError ||
            'Main library directory where organized audiobooks are stored. Import paths are configured below.'
          }
          slotProps={{
            input: {
              endAdornment: (
                <InputAdornment position="end">
                  <Button
                    variant="outlined"
                    size="small"
                    startIcon={<FolderOpenIcon />}
                    onClick={props.handleBrowseLibraryPath}
                  >
                    Browse Server
                  </Button>
                </InputAdornment>
              ),
            },
          }}
        />
        <Alert severity="info" sx={{ mt: 1 }}>
          <Typography variant="caption">
            <strong>Library vs Import Paths:</strong> The library path is where organized audiobooks
            live. Import paths below are watched for new files to import into the library.
          </Typography>
        </Alert>
      </Grid>

      {/* Main Database Section */}
      <Grid size={12}>
        <Typography variant="subtitle1" gutterBottom sx={{ mt: 2, fontWeight: 600 }}>
          Main Database
        </Typography>
        {dbPathIsLocked && (
          <Alert severity="info" sx={{ mb: 2 }}>
            <Typography variant="body2">
              The database location is set by {dbPathLockedBy}, which takes precedence over anything
              saved here. To manage it from this page, remove it there and restart.
            </Typography>
          </Alert>
        )}
        <TextField
          fullWidth
          label="Database Path"
          value={props.settings.databasePath}
          onChange={(e) => props.handleChange('databasePath', e.target.value)}
          disabled={dbPathIsLocked}
          helperText={
            dbPathIsLocked
              ? `Currently in use: ${props.settings.databasePath} (set by ${props.settingLocks.database_path})`
              : 'Where the book database is stored. Takes effect the next time the server starts.'
          }
        />
        <Alert severity="warning" sx={{ mt: 1 }}>
          <Typography variant="caption">
            <strong>Changing this does not move any data.</strong> The server restarts against
            whatever is at the new path, and starts an empty library if nothing is there. Copy the
            database to the new location first, while the server is stopped. The existing database
            is never deleted, so a wrong path is recoverable by putting the old one back.
          </Typography>
        </Alert>
      </Grid>

      {/* Import Paths Section */}
      <Grid size={12}>
        <Typography variant="subtitle1" gutterBottom sx={{ mt: 2, fontWeight: 600 }}>
          Import Paths (Watch Locations)
        </Typography>
        <Divider sx={{ mb: 2 }} />
      </Grid>

      <Grid size={12}>
        <Alert severity="info" sx={{ mb: 2 }}>
          <strong>Import Paths</strong> are watched for new audiobook files. Files found here are
          scanned and imported into the main library path where they are organized.
        </Alert>

        <Box>
          {props.importPaths.length === 0 ? (
            <Alert severity="warning" sx={{ mb: 2 }}>
              No import folders configured. Add folders to automatically import audiobooks from
              specific locations.
            </Alert>
          ) : (
            <List>
              {props.importPaths.map((folder) => {
                const scanStatus = props.scanStatuses[folder.id];
                const errorCount = scanStatus?.errors?.length || 0;
                const isScanning = scanStatus?.status === 'scanning';
                let secondaryText = `${folder.book_count || 0} books`;
                if (scanStatus) {
                  if (scanStatus.status === 'scanning') {
                    secondaryText = `Scanning... Scanned ${scanStatus.scanned} files`;
                  } else if (scanStatus.status === 'complete') {
                    if (errorCount > 0) {
                      secondaryText =
                        'Scan complete. Found ' +
                        scanStatus.scanned +
                        ' audiobooks, ' +
                        errorCount +
                        ' errors.';
                    } else {
                      secondaryText = 'Scan complete. Found ' + scanStatus.scanned + ' audiobooks.';
                    }
                  } else if (scanStatus.status === 'cancelled') {
                    secondaryText = 'Scan cancelled. Processed ' + scanStatus.scanned + ' files.';
                  } else if (scanStatus.status === 'interrupted') {
                    secondaryText = scanStatus.message ?? 'Scan interrupted.';
                  } else if (scanStatus.status === 'error') {
                    if (scanStatus.message) {
                      secondaryText = `Scan failed: ${scanStatus.message}`;
                    } else {
                      secondaryText =
                        errorCount > 0 ? `Scan failed. ${errorCount} errors.` : 'Scan failed.';
                    }
                  }
                }

                return (
                  <ListItem
                    key={folder.id}
                    secondaryAction={
                      <Stack direction="row" spacing={1}>
                        {scanStatus && errorCount > 0 && (
                          <Button
                            size="small"
                            onClick={() => props.handleViewScanErrors(folder, scanStatus)}
                          >
                            View Errors
                          </Button>
                        )}
                        {isScanning && (
                          <Button
                            size="small"
                            color="error"
                            variant="outlined"
                            onClick={() => props.handleRequestCancelScan(folder)}
                          >
                            Cancel Scan
                          </Button>
                        )}
                        <Button
                          size="small"
                          variant="outlined"
                          onClick={() => props.handleScanImportFolder(folder)}
                          disabled={isScanning}
                        >
                          {isScanning ? 'Scanning...' : 'Scan'}
                        </Button>
                        <IconButton
                          edge="end"
                          onClick={() => props.handleRemoveImportFolder(folder.id)}
                        >
                          <DeleteIcon />
                        </IconButton>
                      </Stack>
                    }
                  >
                    <ListItemIcon>
                      <FolderIcon />
                    </ListItemIcon>
                    <ListItemText
                      primary={folder.path}
                      secondary={
                        folder.missing
                          ? 'Folder missing. Check the path or reconnect the drive.'
                          : secondaryText
                      }
                    />
                  </ListItem>
                );
              })}
            </List>
          )}

          <Button
            variant="contained"
            startIcon={<AddIcon />}
            onClick={() => props.setAddFolderDialogOpen(true)}
            sx={{ mt: 2 }}
          >
            Add Import Path
          </Button>
        </Box>
      </Grid>

      {/* Protected Paths Section */}
      <Grid size={12}>
        <Paper sx={{ p: 3, mb: 3 }}>
          <Typography
            variant="subtitle1"
            gutterBottom
            sx={{
              fontWeight: 600,
            }}
          >
            Protected Paths
          </Typography>
          <Typography
            variant="body2"
            sx={{
              color: 'text.secondary',
              mb: 2,
            }}
          >
            Paths that the organizer will never move or delete files from. One path per line. These
            are typically your Deluge download directories.
          </Typography>
          <TextField
            multiline
            minRows={3}
            maxRows={10}
            fullWidth
            placeholder={'/mnt/downloads/audiobooks\n/mnt/media/deluge'}
            value={props.settings.protectedPaths}
            disabled
            size="small"
            label="Protected Paths"
            helperText="Not editable here since the integrations update: protected paths are now the library's core.library.protected_paths setting, which this page cannot read or write yet."
          />
        </Paper>
      </Grid>

      {/* Deluge Settings */}
      <Grid size={12}>
        <DelugeSettingsTab envLocked={props.envLocked} settingLocks={props.settingLocks} />
      </Grid>
    </Grid>
  );
}
