// file: web/src/components/settings/OpenLibraryDumps.test.tsx
// version: 1.1.0
// guid: 3f6b2d8e-91a4-4c7e-b5d2-7a0e4c9f1b63
// last-edited: 2026-12-06

import { act, render, screen, fireEvent, waitFor } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import { OpenLibraryDumps } from './OpenLibraryDumps';
import * as api from '../../services/api';
import { useOperationsStore, type ActiveOperation } from '../../stores/useOperationsStore';

vi.mock('../../services/api', async () => {
  const actual = await vi.importActual<typeof api>('../../services/api');
  return {
    ...actual,
    getOLDumpStatus: vi.fn(),
    startOLDumpDownload: vi.fn(),
    startOLDumpImport: vi.fn(),
  };
});

const idle: api.OLDumpStatus = { enabled: true, downloads: {} };

function downloading(downloaded: number, total: number): api.OLDumpStatus {
  return {
    enabled: true,
    downloads: {
      editions: { dump_type: 'editions', status: 'downloading', downloaded, total_size: total },
    },
  };
}

function seedOps(ops: ActiveOperation[]) {
  const operations = Object.fromEntries(ops.map((op) => [op.id, op]));
  const live = ops.filter((op) => !['completed', 'failed', 'canceled'].includes(op.status));
  act(() => {
    useOperationsStore.setState({
      operations,
      activeOperations: ops,
      liveOperations: live,
    });
  });
}

const downloadOp = (status: string, message = ''): ActiveOperation => ({
  id: 'op-dl-1',
  def_id: 'openlibrary.download',
  type: 'download',
  status,
  progress: 0,
  total: 0,
  message,
});

function downloadButton() {
  return screen.getByRole('button', { name: /download latest dumps|downloading|starting/i });
}

describe('OpenLibraryDumps download button', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    seedOps([]);
  });

  it('switches to Downloading and stays disabled after a click', async () => {
    vi.mocked(api.getOLDumpStatus).mockResolvedValue(idle);
    vi.mocked(api.startOLDumpDownload).mockResolvedValue({
      message: 'download started',
      types: ['editions'],
      operation_id: 'op-dl-1',
    });

    render(<OpenLibraryDumps />);
    await waitFor(() => expect(downloadButton()).toHaveTextContent('Download Latest Dumps'));
    expect(downloadButton()).toBeEnabled();

    fireEvent.click(downloadButton());

    await waitFor(() => expect(api.startOLDumpDownload).toHaveBeenCalledTimes(1));
    // The start request has returned but the op has not ended: still busy.
    await waitFor(() => expect(downloadButton()).toHaveTextContent('Downloading…'));
    expect(downloadButton()).toBeDisabled();

    // Once the server reports progress, the label carries it.
    vi.mocked(api.getOLDumpStatus).mockResolvedValue(downloading(250, 1000));
    seedOps([downloadOp('running')]);
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await waitFor(() => expect(downloadButton()).toHaveTextContent('Downloading… 25%'));
    expect(downloadButton()).toBeDisabled();

    // When the op completes, the button comes back.
    vi.mocked(api.getOLDumpStatus).mockResolvedValue(idle);
    seedOps([downloadOp('completed')]);
    await waitFor(() => expect(downloadButton()).toHaveTextContent('Download Latest Dumps'));
    expect(downloadButton()).toBeEnabled();
  });

  it('restores the downloading state on page load from a running op', async () => {
    vi.mocked(api.getOLDumpStatus).mockResolvedValue(idle);
    seedOps([downloadOp('queued')]);

    render(<OpenLibraryDumps />);

    await waitFor(() => expect(downloadButton()).toHaveTextContent('Downloading…'));
    expect(downloadButton()).toBeDisabled();
  });

  it('restores the downloading state on page load from the status endpoint', async () => {
    vi.mocked(api.getOLDumpStatus).mockResolvedValue(downloading(500, 1000));

    render(<OpenLibraryDumps />);

    await waitFor(() => expect(downloadButton()).toHaveTextContent('Downloading… 50%'));
    expect(downloadButton()).toBeDisabled();
  });

  it('shows an error and re-enables the button when the download fails', async () => {
    vi.mocked(api.getOLDumpStatus).mockResolvedValue(idle);
    seedOps([downloadOp('running')]);

    render(<OpenLibraryDumps />);
    await waitFor(() => expect(downloadButton()).toBeDisabled());

    seedOps([downloadOp('failed', 'connection reset by peer')]);

    expect(
      await screen.findByText('Download failed: connection reset by peer')
    ).toBeInTheDocument();
    await waitFor(() => expect(downloadButton()).toHaveTextContent('Download Latest Dumps'));
    expect(downloadButton()).toBeEnabled();
  });

  it('shows the start error and re-enables the button when the request fails', async () => {
    vi.mocked(api.getOLDumpStatus).mockResolvedValue(idle);
    vi.mocked(api.startOLDumpDownload).mockRejectedValue(
      new Error('openlibrary_dump_dir not configured')
    );

    render(<OpenLibraryDumps />);
    await waitFor(() => expect(downloadButton()).toBeEnabled());
    fireEvent.click(downloadButton());

    expect(await screen.findByText('openlibrary_dump_dir not configured')).toBeInTheDocument();
    expect(downloadButton()).toBeEnabled();
  });
});

const importOp = (status: string, message = ''): ActiveOperation => ({
  id: 'op-imp-1',
  def_id: 'openlibrary.import',
  // What fromV2 gives a server-loaded op: the def id's tail, not 'ol_dump_import'.
  type: 'import',
  status,
  progress: 0,
  total: 0,
  message,
});

function importButton() {
  return screen.getByRole('button', { name: /import to local db|importing/i });
}

describe('OpenLibraryDumps import button', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.getOLDumpStatus).mockResolvedValue(idle);
    seedOps([]);
  });

  it('restores the importing state on page load from a server-loaded op', async () => {
    seedOps([importOp('running')]);

    render(<OpenLibraryDumps />);

    await waitFor(() => expect(importButton()).toHaveTextContent('Importing...'));
    expect(importButton()).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Delete Data' })).toBeDisabled();
  });

  it('stays disabled after a click until the op ends, then re-enables', async () => {
    vi.mocked(api.startOLDumpImport).mockResolvedValue({
      message: 'import started',
      operation_id: 'op-imp-1',
    } as Awaited<ReturnType<typeof api.startOLDumpImport>>);

    render(<OpenLibraryDumps />);
    await waitFor(() => expect(importButton()).toBeEnabled());
    fireEvent.click(importButton());
    await waitFor(() => expect(api.startOLDumpImport).toHaveBeenCalledTimes(1));

    // The server's copy of the op replaces the placeholder: still busy.
    seedOps([importOp('running')]);
    await waitFor(() => expect(importButton()).toHaveTextContent('Importing...'));
    expect(importButton()).toBeDisabled();

    seedOps([importOp('completed')]);
    await waitFor(() => expect(importButton()).toHaveTextContent('Import to Local DB'));
    expect(importButton()).toBeEnabled();
  });

  it('shows an error when the import fails', async () => {
    seedOps([importOp('running')]);

    render(<OpenLibraryDumps />);
    await waitFor(() => expect(importButton()).toBeDisabled());

    seedOps([importOp('failed', 'store is read-only')]);

    expect(await screen.findByText('Import failed: store is read-only')).toBeInTheDocument();
    expect(importButton()).toBeEnabled();
  });
});
