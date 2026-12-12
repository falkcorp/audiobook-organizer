// file: web/src/hooks/__tests__/useBackupHandlers.test.ts
// version: 1.0.1
// guid: 11a15723-c35e-4686-891d-4cea739b32a9
// last-edited: 2026-12-12

import { act, renderHook } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as api from '../../services/api';
import {
  BackupRequestError,
  type BackupRestoreStaged,
  type BackupsClient,
} from '../../services/coreBackups';
import {
  restoreFailedMessage,
  restoreStagedMessage,
  useBackupHandlers,
} from '../useBackupHandlers';

// A legacy archive HEAD wrote (pre_provenance): restoring it is a foreign restore.
const target: api.BackupInfo = {
  id: 'legacy-audiobooks_pebble_20261109_010203',
  name: 'audiobooks_pebble_20261109_010203.tar.gz',
  size: 42,
  created_at: '2026-11-09T01:02:03Z',
  format: 'legacy-abo/0',
  provenance: 'pre_provenance',
};

function fakeClient(): BackupsClient & { restore: ReturnType<typeof vi.fn> } {
  return {
    list: vi.fn(),
    create: vi.fn(),
    remove: vi.fn(),
    importArchive: vi.fn(),
    restore: vi.fn(),
    revert: vi.fn(),
    pending: vi.fn(),
    cancelRestore: vi.fn(),
    downloadUrl: vi.fn(),
  } as unknown as BackupsClient & { restore: ReturnType<typeof vi.fn> };
}

function harness(client: BackupsClient, restoreTarget: api.BackupInfo = target, restoreVerify = true) {
  const setBackupNotice = vi.fn();
  const setRestoreDialogOpen = vi.fn();
  const setRestoreInProgress = vi.fn();
  const { result } = renderHook(() =>
    useBackupHandlers({
      setBackups: vi.fn(),
      setBackupNotice,
      setBackupsLoading: vi.fn(),
      setRestoreTarget: vi.fn(),
      setRestoreDialogOpen,
      setRestoreInProgress,
      setDeleteBackupTarget: vi.fn(),
      setDeleteBackupInProgress: vi.fn(),
      setCreateBackupInProgress: vi.fn(),
      setNewFolderPath: vi.fn(),
      restoreTarget,
      restoreVerify,
      deleteBackupTarget: null,
      client,
    })
  );
  return { result, setBackupNotice, setRestoreDialogOpen, setRestoreInProgress };
}

const staged: BackupRestoreStaged = {
  pending: {
    archive_id: target.id,
    kind: 'archive',
    staged_at: '2026-12-08T01:02:03Z',
    expires_at: '2026-12-09T01:02:03Z',
    warnings: [],
  },
  restart_required: true,
};

describe('useBackupHandlers restore (core POST /backups/{id}/restore stages and restarts)', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('stages through core with restart, reports it, closes the dialog and does not reload', async () => {
    const client = fakeClient();
    client.restore.mockResolvedValue(staged);
    const reload = vi.fn();
    vi.spyOn(window, 'location', 'get').mockReturnValue({ ...window.location, reload });
    const h = harness(client);

    await act(async () => {
      await h.result.current.handleConfirmRestore();
    });

    // restart: true keeps HEAD's restore-then-restart (the drain sends the
    // shutdown frame the reconnect overlay waits for); a legacy archive is foreign.
    expect(client.restore).toHaveBeenCalledWith(target.id, { verify: 'open', foreign: true, restart: true });
    expect(h.setBackupNotice).toHaveBeenLastCalledWith({
      severity: 'info',
      message: restoreStagedMessage(staged),
    });
    expect(restoreStagedMessage(staged)).toContain(target.id);
    expect(restoreStagedMessage(staged)).toContain('restarting');
    expect(h.setRestoreDialogOpen).toHaveBeenCalledWith(false);
    expect(h.setRestoreInProgress).toHaveBeenLastCalledWith(false);
    // The reload would race the restart; the App's reconnect overlay
    // reloads once the server answers again.
    expect(reload).not.toHaveBeenCalled();
  });

  it('restores this install\'s own archive as not foreign, and verify off as a weak checksum', async () => {
    const client = fakeClient();
    client.restore.mockResolvedValue(staged);
    const own: api.BackupInfo = { ...target, id: 'b-own', provenance: 'own', format: 'mediacore-backup/1' };
    const h = harness(client, own, false);

    await act(async () => {
      await h.result.current.handleConfirmRestore();
    });

    expect(client.restore).toHaveBeenCalledWith('b-own', {
      verify: 'checksum',
      allow_weak_verify: true,
      restart: true,
    });
  });

  it('shows the server reason for a refused restore and keeps the dialog open', async () => {
    const client = fakeClient();
    client.restore.mockRejectedValue(
      new BackupRequestError({
        operation: 'restore',
        status: 409,
        code: 'swap_pending',
        detail: 'a restore or reset is already staged',
        requestId: 'r1',
        retryAfterMs: null,
      })
    );
    vi.spyOn(console, 'error').mockImplementation(() => {});
    const h = harness(client);

    await act(async () => {
      await h.result.current.handleConfirmRestore();
    });

    expect(h.setBackupNotice).toHaveBeenLastCalledWith({
      severity: 'error',
      message: 'Restore refused: a restore or reset is already staged',
    });
    expect(h.setRestoreDialogOpen).not.toHaveBeenCalledWith(false);
    expect(h.setRestoreInProgress).toHaveBeenLastCalledWith(false);
  });

  it('says only that the restore failed when the error carries no server reason', () => {
    expect(restoreFailedMessage(new TypeError('Failed to fetch'))).toBe(
      'Failed to restore backup.'
    );
    expect(restoreFailedMessage(new api.ApiError('', 500))).toBe('Failed to restore backup.');
  });
});
