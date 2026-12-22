// file: web/src/components/BackupOverdueBanner.test.tsx
// guid: a987bebc-54cb-4cca-bf71-3b716504a048

import { act, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { BOOKS_PERMISSIONS } from '../generated/permissions';
import { useHasPermission } from '../hooks/useLibraryPermission';
import { settingsPanelPath } from '../lib/pagePaths';
import * as api from '../services/api';
import { BackupOverdueBanner } from './BackupOverdueBanner';

vi.mock('../services/api');
vi.mock('../hooks/useLibraryPermission');

const TEXT = 'No full database backup has succeeded for over a day.';
const POLL_MS = 10 * 60 * 1000;
const status = (degraded?: string[]) => ({ status: 'ok', degraded }) as api.SystemStatus;

async function show(ui = <BackupOverdueBanner />) {
  render(<MemoryRouter>{ui}</MemoryRouter>);
  await act(() => vi.advanceTimersByTimeAsync(0));
}

describe('BackupOverdueBanner', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.mocked(useHasPermission).mockReset().mockReturnValue(true);
    vi.mocked(api.getSystemStatus).mockReset().mockResolvedValue(status(['backup_overdue']));
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('warns and links to the backups when the backup is overdue', async () => {
    await show();
    expect(screen.getByText(TEXT)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Backups' })).toHaveAttribute('href', settingsPanelPath('library'));
    expect(useHasPermission).toHaveBeenCalledWith(BOOKS_PERMISSIONS.SETTINGS_MANAGE);
  });

  it('has no settings link where there is no settings page', async () => {
    await show(<BackupOverdueBanner settingsLink={false} />);
    expect(screen.getByText(TEXT)).toBeInTheDocument();
    expect(screen.queryByRole('link')).not.toBeInTheDocument();
  });

  it.each([[undefined], [[]], [['mail_failed']]])('shows nothing for degraded %j', async (degraded) => {
    vi.mocked(api.getSystemStatus).mockResolvedValue(status(degraded));
    await show();
    expect(screen.queryByText(TEXT)).not.toBeInTheDocument();
  });

  it('does not ask for a user who may not read the status', async () => {
    vi.mocked(useHasPermission).mockReturnValue(false);
    await show();
    expect(api.getSystemStatus).not.toHaveBeenCalled();
    expect(screen.queryByText(TEXT)).not.toBeInTheDocument();
  });

  it('keeps the warning through a failed read and drops it once a backup succeeds', async () => {
    await show();
    vi.mocked(api.getSystemStatus).mockRejectedValueOnce(new Error('restarting'));
    await act(() => vi.advanceTimersByTimeAsync(POLL_MS));
    expect(screen.getByText(TEXT)).toBeInTheDocument();
    vi.mocked(api.getSystemStatus).mockResolvedValue(status([]));
    await act(() => vi.advanceTimersByTimeAsync(POLL_MS));
    expect(screen.queryByText(TEXT)).not.toBeInTheDocument();
  });
});
