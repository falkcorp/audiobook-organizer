// file: web/src/components/operations/RestoreOfferAction.test.tsx
// guid: 0025b643-0aa5-4c58-8199-39830a62b7a8

import { beforeEach, describe, expect, it, vi } from 'vitest';
import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { renderWithProviders } from '../../test/renderWithProviders';
import RestoreOfferAction from './RestoreOfferAction';
import { clearRestoreOfferCache } from './restoreOfferCache';
import * as api from '../../services/api';
import { ApiError } from '../../services/apiError';

vi.mock('../../services/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../services/api')>()),
  getOperationResult: vi.fn(),
  getRestorePreview: vi.fn(),
  restoreToBeforeRun: vi.fn(),
}));

const result = vi.mocked(api.getOperationResult);
const preview = vi.mocked(api.getRestorePreview);
const restore = vi.mocked(api.restoreToBeforeRun);

const OFFER = { point: 'pt-1', taken_at: '2026-12-21T10:15:00Z', reason: 'Most items failed' };
const PREVIEW: api.RestorePreview = {
  point: 'pt-1',
  taken_at: OFFER.taken_at,
  other_runs: [],
  has_file_changes: false,
  files_to_move: 0,
  copies_left: 0,
  files_missing: 0,
  missing_paths: [],
};

async function openDialog() {
  renderWithProviders(<RestoreOfferAction opId="run-1" />);
  await userEvent.click(await screen.findByTestId('restore-offer-button'));
}

beforeEach(() => {
  vi.clearAllMocks();
  clearRestoreOfferCache();
  result.mockResolvedValue({ result_data: { restore_offer: OFFER } });
});

describe('RestoreOfferAction', () => {
  it('shows nothing for a run without an offer', async () => {
    result.mockResolvedValue({ result_data: { applied: 3 } });
    renderWithProviders(<RestoreOfferAction opId="run-1" />);
    await waitFor(() => expect(result).toHaveBeenCalled());
    expect(screen.queryByTestId('restore-offer-button')).toBeNull();
  });

  it('offers the restore with the time the point was taken', async () => {
    renderWithProviders(<RestoreOfferAction opId="run-1" />);
    const button = await screen.findByTestId('restore-offer-button');
    expect(button).toHaveTextContent(/Restore database to before this run \(taken /);
  });

  it('shows a loading state, then the preview', async () => {
    let resolve!: (p: api.RestorePreview) => void;
    preview.mockReturnValue(new Promise((r) => (resolve = r)));
    await openDialog();
    expect(screen.getByTestId('restore-loading')).toBeInTheDocument();
    resolve(PREVIEW);
    expect(await screen.findByTestId('restore-preview')).toBeInTheDocument();
    expect(screen.getByTestId('restore-no-other-runs')).toBeInTheDocument();
    expect(screen.queryByTestId('restore-loading')).toBeNull();
  });

  it('lists the other runs the restore also undoes and what happens to the files', async () => {
    preview.mockResolvedValue({
      ...PREVIEW,
      has_file_changes: true,
      files_to_move: 1234,
      copies_left: 1,
      files_missing: 2,
      missing_paths: ['/gotham/lost.mp3', '/gotham/gone.mp3'],
      other_runs: [{ id: 'run-2', kind: 'books.organize', started_at: '2026-12-21T11:00:00Z' }],
    });
    await openDialog();
    const others = await screen.findByTestId('restore-other-runs');
    expect(others).toHaveTextContent('1 other run');
    expect(others).toHaveTextContent('books.organize (run-2)');
    expect(screen.getByTestId('restore-files-note')).toHaveTextContent('1,234 files moved');
    expect(screen.getByTestId('restore-copies-note')).toHaveTextContent('1 file copied');
    expect(screen.getByTestId('restore-missing')).toHaveTextContent('/gotham/gone.mp3');
  });

  it('enables the submit only once the run id is typed', async () => {
    preview.mockResolvedValue(PREVIEW);
    await openDialog();
    const submit = await screen.findByRole('button', { name: 'Restore database' });
    expect(submit).toBeDisabled();
    const box = screen.getByLabelText('Type the run id to confirm');
    await userEvent.type(box, 'run-');
    expect(submit).toBeDisabled();
    await userEvent.type(box, '1');
    expect(submit).toBeEnabled();
  });

  it('shows the restarting state after a submit', async () => {
    preview.mockResolvedValue(PREVIEW);
    restore.mockResolvedValue({ point: 'pt-1', restarting: true });
    await openDialog();
    await userEvent.type(await screen.findByLabelText('Type the run id to confirm'), 'run-1');
    await userEvent.click(screen.getByRole('button', { name: 'Restore database' }));
    expect(restore).toHaveBeenCalledWith('run-1');
    expect(await screen.findByTestId('restore-restarting')).toHaveTextContent(
      'Restoring, the server will restart'
    );
    expect(screen.queryByRole('button', { name: 'Restore database' })).toBeNull();
  });

  it('says so when the files take longer than the request', async () => {
    preview.mockResolvedValue(PREVIEW);
    restore.mockResolvedValue({ point: 'pt-1', restarting: false, pending: true, run_id: 'r' });
    await openDialog();
    await userEvent.type(await screen.findByLabelText('Type the run id to confirm'), 'run-1');
    await userEvent.click(screen.getByRole('button', { name: 'Restore database' }));
    expect(await screen.findByTestId('restore-working')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Close' })).toBeEnabled();
  });

  it('names the job in the way and says nothing restarted', async () => {
    preview.mockResolvedValue(PREVIEW);
    restore.mockRejectedValue(
      new ApiError('another job is writing to the library', 409, {
        error: 'another job is writing to the library',
        blocked: 'books.library.scan (run 7)',
        run_id: 'rev-1',
      })
    );
    await openDialog();
    await userEvent.type(await screen.findByLabelText('Type the run id to confirm'), 'run-1');
    await userEvent.click(screen.getByRole('button', { name: 'Restore database' }));
    const failed = await screen.findByTestId('restore-run-failed');
    expect(failed).toHaveTextContent('books.library.scan (run 7)');
    expect(failed).toHaveTextContent('the server did not restart');
    expect(screen.queryByTestId('restore-restarting')).toBeNull();
  });

  it.each([401, 403])('turns a %i refusal into a readable message', async (status) => {
    preview.mockRejectedValue(new ApiError('Forbidden', status));
    await openDialog();
    expect(await screen.findByTestId('restore-refused')).toHaveTextContent(
      'interactive owner or admin sign-in'
    );
  });
});
