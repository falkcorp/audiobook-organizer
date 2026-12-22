// file: web/src/components/review/PublishersPanel.test.tsx
// guid: fae52e05-6b20-4e1a-8402-c325ab8a83a3

/**
 * The Publishers sub-view: what it adds to the shared panel (NarratorsPanel.test
 * covers the rest): the typed name, the spellings books carry, and a group with
 * nothing to fold in that still needs its books respelled.
 */

import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import * as api from '../../services/api';
import { PublishersPanel } from './PublishersPanel';
import * as reads from './lanes/publishersReads';
import type { AuthorsLane } from './lanes/useAuthorsLane';

vi.mock('../../services/api');
vi.mock('./lanes/publishersReads');
vi.mock('../toast/ToastProvider', () => ({ useToast: () => ({ toast: vi.fn() }) }));

const lane = { view: 'publishers', setView: vi.fn() } as unknown as AuthorsLane;

const tantor: reads.PublisherGroup = {
  canonical: {
    id: 1,
    name: 'Tantor Audio',
    book_count: 1500,
    written: [
      { text: 'Tantor Audio', book_count: 1490 },
      { text: 'TANTOR AUDIO', book_count: 10 },
    ],
  },
  variants: [
    {
      id: 2,
      name: 'Tantor Media',
      book_count: 200,
      written: [{ text: 'Tantor Media', book_count: 200 }],
    },
  ],
  book_count: 1700,
  exact: false,
};
const podium: reads.PublisherGroup = {
  canonical: {
    id: 5,
    name: 'Podium Audio',
    book_count: 12,
    written: [
      { text: 'Podium Audio', book_count: 11 },
      { text: 'podium audio', book_count: 1 },
    ],
  },
  variants: [],
  book_count: 12,
  exact: true,
};

describe('PublishersPanel', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(reads.fetchPublisherGroups).mockResolvedValue({
      groups: [tantor, podium],
      totalPublishers: 900,
    });
    vi.mocked(reads.startPublisherMerge).mockResolvedValue('run-1');
    vi.mocked(api.pollOperationV2).mockResolvedValue({ status: 'completed' } as api.OperationV2);
  });

  it('merges under the typed name', async () => {
    const user = userEvent.setup();
    render(<PublishersPanel authors={lane} />);
    const card = await screen.findByTestId('publisher-group-1');
    expect(within(card).getByText(/also written TANTOR AUDIO \(10\)/)).toBeTruthy();
    const name = within(card).getByTestId('publisher-name-1');
    await user.clear(name);
    await user.type(name, 'Tantor');
    await user.click(within(card).getByTestId('publisher-merge-1'));
    await waitFor(() => expect(reads.startPublisherMerge).toHaveBeenCalledWith(1, [2], 'Tantor'));
  });

  it('fixes the spelling of a publisher with nothing to fold in', async () => {
    const user = userEvent.setup();
    render(<PublishersPanel authors={lane} />);
    const button = await screen.findByTestId('publisher-merge-5');
    expect(button.textContent).toContain('Fix spelling');
    await user.click(button);
    await waitFor(() => expect(reads.startPublisherMerge).toHaveBeenCalledWith(5, [], 'Podium Audio'));
  });
});
