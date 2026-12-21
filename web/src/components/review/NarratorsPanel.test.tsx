// file: web/src/components/review/NarratorsPanel.test.tsx
// guid: 9657b5eb-d3a1-4f6c-8bbc-4a76ae36d73f

/**
 * The Narrators sub-view: groups load, the keeper and the left-out variants
 * shape the merge request, and a merged group leaves the list. Reads, the merge
 * start and the run poll are mocked at their module boundaries.
 */

import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import * as api from '../../services/api';
import { NarratorsPanel } from './NarratorsPanel';
import * as reads from './lanes/narratorsReads';
import type { AuthorsLane } from './lanes/useAuthorsLane';

vi.mock('../../services/api');
vi.mock('./lanes/narratorsReads');
const toast = vi.fn();
vi.mock('../toast/ToastProvider', () => ({ useToast: () => ({ toast }) }));

const lane = { view: 'narrators', setView: vi.fn() } as unknown as AuthorsLane;

const bray: reads.NarratorGroup = {
  canonical: { id: 1, name: 'R.C. Bray', book_count: 168 },
  variants: [
    { id: 2, name: 'R. C. Bray', book_count: 7 },
    { id: 3, name: 'Bray, R.C.', book_count: 1 },
  ],
  book_count: 176,
};

describe('NarratorsPanel', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(reads.fetchNarratorGroups).mockResolvedValue({
      groups: [bray],
      totalNarrators: 3588,
    });
    vi.mocked(reads.startNarratorMerge).mockResolvedValue('run-1');
    vi.mocked(api.pollOperationV2).mockResolvedValue({ status: 'completed' } as api.OperationV2);
  });

  it('merges the chosen keeper with the variants left in', async () => {
    const user = userEvent.setup();
    render(<NarratorsPanel authors={lane} />);
    const card = await screen.findByTestId('narrator-group-1');
    expect(within(card).getAllByText('R.C. Bray').length).toBeGreaterThan(0);

    await user.click(within(card).getByLabelText('Keep R. C. Bray'));
    await user.click(within(card).getByLabelText('Merge Bray, R.C.'));
    await user.click(within(card).getByTestId('narrator-merge-1'));

    await waitFor(() => expect(reads.startNarratorMerge).toHaveBeenCalledWith(2, [1]));
    expect(api.pollOperationV2).toHaveBeenCalledWith('run-1', undefined, expect.any(Number));
    await waitFor(() => expect(screen.queryByTestId('narrator-group-1')).toBeNull());
    expect(toast).toHaveBeenCalledWith(expect.stringContaining('Undo is in Activity'), 'success');
  });

  it('keeps a group whose merge did not finish and says why', async () => {
    vi.mocked(api.pollOperationV2).mockResolvedValue({
      status: 'failed',
      error_message: 'boom',
    } as api.OperationV2);
    const user = userEvent.setup();
    render(<NarratorsPanel authors={lane} />);
    await user.click(await screen.findByTestId('narrator-merge-1'));
    await waitFor(() =>
      expect(toast).toHaveBeenCalledWith(expect.stringContaining('boom'), 'error')
    );
    expect(screen.getByTestId('narrator-group-1')).toBeTruthy();
  });

  it('offers Merge all for same-spelling groups only', async () => {
    const ocampo: reads.NarratorGroup = {
      canonical: { id: 9, name: 'Ram\u00f3n de Ocampo', book_count: 41 },
      variants: [{ id: 10, name: 'Ramon de Ocampo', book_count: 3 }],
      book_count: 44,
      exact: true,
    };
    vi.mocked(reads.fetchNarratorGroups).mockResolvedValue({
      groups: [bray, ocampo],
      totalNarrators: 3588,
    });
    render(<NarratorsPanel authors={lane} />);
    const card = await screen.findByTestId('narrator-group-1');
    expect(within(card).getByText('Similar name: check')).toBeTruthy();
    expect(within(screen.getByTestId('narrator-group-9')).getByText('Same spelling')).toBeTruthy();
    expect(screen.getByRole('button', { name: /Merge all \(1\)/ })).toBeTruthy();
  });

  it('says when there is nothing to merge', async () => {
    vi.mocked(reads.fetchNarratorGroups).mockResolvedValue({ groups: [], totalNarrators: 12 });
    render(<NarratorsPanel authors={lane} />);
    expect((await screen.findByTestId('narrators-empty')).textContent).toContain('12 narrators');
  });
});
