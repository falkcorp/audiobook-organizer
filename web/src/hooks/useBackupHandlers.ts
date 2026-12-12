// file: web/src/hooks/useBackupHandlers.ts
// version: 1.1.1
// guid: b2c3d4e5-f6a7-8901-bcde-f12345678901
// last-edited: 2026-12-12

import type { Dispatch, SetStateAction } from 'react';
import * as api from '../services/api';
import {
  BackupRequestError,
  createBackupsClient,
  type BackupRestoreStaged,
  type BackupsClient,
} from '../services/coreBackups';

// Backups are core's since the F8-04a flip (/api/core/v1/backups*). One client
// for the page; a test hands its own (UseBackupHandlersParams.client).
const defaultClient: BackupsClient = createBackupsClient();

type BackupNotice = { severity: 'success' | 'error' | 'info'; message: string } | null;

export interface UseBackupHandlersParams {
  setBackups: Dispatch<SetStateAction<api.BackupInfo[]>>;
  setBackupNotice: Dispatch<SetStateAction<BackupNotice>>;
  setBackupsLoading: Dispatch<SetStateAction<boolean>>;
  setRestoreTarget: Dispatch<SetStateAction<api.BackupInfo | null>>;
  setRestoreDialogOpen: Dispatch<SetStateAction<boolean>>;
  setRestoreInProgress: Dispatch<SetStateAction<boolean>>;
  setDeleteBackupTarget: Dispatch<SetStateAction<api.BackupInfo | null>>;
  setDeleteBackupInProgress: Dispatch<SetStateAction<boolean>>;
  setCreateBackupInProgress: Dispatch<SetStateAction<boolean>>;
  setNewFolderPath: Dispatch<SetStateAction<string>>;
  restoreTarget: api.BackupInfo | null;
  restoreVerify: boolean;
  deleteBackupTarget: api.BackupInfo | null;
  /** The SEC5-8 gate's refuse(): true when a failure was the auth-off refusal (shown as the notice in the dialog). */
  refuse?: (err: unknown) => boolean;
  /** The core backups client; the page's own by default. */
  client?: BackupsClient;
}

export interface UseBackupHandlersReturn {
  loadBackups: () => Promise<void>;
  handleCreateBackup: () => Promise<void>;
  handleRequestRestore: (backup: api.BackupInfo) => void;
  handleConfirmRestore: () => Promise<void>;
  handleRequestDeleteBackup: (backup: api.BackupInfo) => void;
  handleConfirmDeleteBackup: () => Promise<void>;
  handleFolderBrowserSelect: (path: string, isDir: boolean) => void;
}

/** The notice for a staged restore (POST /api/core/v1/backups/{id}/restore's 202). */
export function restoreStagedMessage(staged: BackupRestoreStaged): string {
  return (
    `Restore of ${staged.pending.archive_id} staged. The server is restarting to apply it; ` +
    'this page reloads when it is back.'
  );
}

/**
 * The notice for a refused restore: the server's own reason (a restore or
 * reset already staged, a failed verification, no owner set yet, a backup no
 * longer listed), which says what to do next.
 */
export function restoreFailedMessage(error: unknown): string {
  if (error instanceof BackupRequestError && (error.detail || error.code)) {
    return `Restore refused: ${error.detail || error.code}`;
  }
  if (error instanceof api.ApiError && error.message) {
    return `Restore refused: ${error.message}`;
  }
  return 'Failed to restore backup.';
}

export function useBackupHandlers(
  params: UseBackupHandlersParams
): UseBackupHandlersReturn {
  const {
    setBackups,
    setBackupNotice,
    setBackupsLoading,
    setRestoreTarget,
    setRestoreDialogOpen,
    setRestoreInProgress,
    setDeleteBackupTarget,
    setDeleteBackupInProgress,
    setCreateBackupInProgress,
    setNewFolderPath,
    restoreTarget,
    restoreVerify,
    deleteBackupTarget,
    refuse,
    client = defaultClient,
  } = params;

  const loadBackups = async () => {
    setBackupsLoading(true);
    try {
      const data = await client.list();
      const sorted = [...(data.backups || [])].sort(
        (a, b) =>
          new Date(b.created_at).getTime() - new Date(a.created_at).getTime()
      );
      setBackups(sorted);
    } catch (error) {
      console.error('Failed to load backups:', error);
      setBackupNotice({
        severity: 'error',
        message: 'Failed to load backups.',
      });
    } finally {
      setBackupsLoading(false);
    }
  };

  const handleCreateBackup = async () => {
    setCreateBackupInProgress(true);
    setBackupNotice(null);
    try {
      // Core runs the backup as a task (202): the archive is listed once it
      // finishes.
      await client.create();
      setBackupNotice({
        severity: 'success',
        message: 'Backup started. It appears in the list when it finishes.',
      });
      await loadBackups();
    } catch (error) {
      console.error('Failed to create backup:', error);
      setBackupNotice({
        severity: 'error',
        message: 'Failed to create backup.',
      });
    } finally {
      setCreateBackupInProgress(false);
    }
  };

  const handleRequestRestore = (backup: api.BackupInfo) => {
    setRestoreTarget(backup);
    setRestoreDialogOpen(true);
  };

  const handleConfirmRestore = async () => {
    if (!restoreTarget) return;
    setRestoreInProgress(true);
    setBackupNotice(null);
    try {
      // The server stages the restore and, asked to (restart: true), restarts
      // to apply it (202). No reload here: the page would race the restart.
      // The server tells every connected page it is going down
      // (core.stream.closed.v1 with reason "shutdown", sent when the listener
      // begins to drain), and the App's reconnect overlay reloads once it
      // answers again, now over the restored database. An archive this
      // install did not make (a legacy or imported one) is a foreign restore.
      const staged = await client.restore(restoreTarget.id, {
        ...(restoreVerify ? { verify: 'open' as const } : { verify: 'checksum' as const, allow_weak_verify: true }),
        ...(restoreTarget.provenance === 'own' ? {} : { foreign: true }),
        restart: true,
      });
      setBackupNotice({
        severity: 'info',
        message: restoreStagedMessage(staged),
      });
      setRestoreDialogOpen(false);
    } catch (error) {
      if (refuse?.(error)) return;
      console.error('Failed to restore backup:', error);
      setBackupNotice({
        severity: 'error',
        message: restoreFailedMessage(error),
      });
    } finally {
      setRestoreInProgress(false);
    }
  };

  const handleRequestDeleteBackup = (backup: api.BackupInfo) => {
    setDeleteBackupTarget(backup);
  };

  const handleConfirmDeleteBackup = async () => {
    if (!deleteBackupTarget) return;
    setDeleteBackupInProgress(true);
    setBackupNotice(null);
    try {
      await client.remove(deleteBackupTarget.id);
      setBackupNotice({
        severity: 'success',
        message: 'Backup deleted successfully.',
      });
      setDeleteBackupTarget(null);
      await loadBackups();
    } catch (error) {
      console.error('Failed to delete backup:', error);
      setBackupNotice({
        severity: 'error',
        message: 'Failed to delete backup.',
      });
    } finally {
      setDeleteBackupInProgress(false);
    }
  };

  const handleFolderBrowserSelect = (path: string, isDir: boolean) => {
    if (isDir) {
      setNewFolderPath(path);
    }
  };

  return {
    loadBackups,
    handleCreateBackup,
    handleRequestRestore,
    handleConfirmRestore,
    handleRequestDeleteBackup,
    handleConfirmDeleteBackup,
    handleFolderBrowserSelect,
  };
}
