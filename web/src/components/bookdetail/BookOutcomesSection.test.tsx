// file: web/src/components/bookdetail/BookOutcomesSection.test.tsx
// version: 1.0.0
// guid: 0c6e2b84-9a17-4f53-8d20-b7a1e5c3f946
// last-edited: 2026-11-29

import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { BookOutcomesSection, parseOutcomeStage } from './BookOutcomesSection';
import * as api from '../../services/api';

vi.mock('../../services/api', async () => {
  const actual = await vi.importActual<typeof import('../../services/api')>('../../services/api');
  return { ...actual, getBookOutcomes: vi.fn(), getBookOutcomesArchived: vi.fn() };
});

const outcomes: api.BookOutcomes = {
  latest: {
    tag_write: {
      stage: 'tag_write',
      result: 'failed',
      reason: 'write_error',
      at: '2026-11-28T10:00:00Z',
    },
  },
  recent_failures: [
    {
      stage: 'tag_write',
      result: 'failed',
      reason: 'write_error',
      at: '2026-11-28T10:00:00Z',
      detail: 'Batcave.m4b: disk full',
    },
  ],
  archive: {
    tag_write: {
      count: 41,
      first: '2026-01-02T00:00:00Z',
      last: '2026-10-01T00:00:00Z',
      by_reason: { write_error: 41 },
    },
  },
};

describe('BookOutcomesSection', () => {
  beforeEach(() => {
    vi.mocked(api.getBookOutcomes).mockResolvedValue(outcomes);
    vi.mocked(api.getBookOutcomesArchived).mockResolvedValue({
      stage: 'tag_write',
      archived: [
        { stage: 'tag_write', result: 'failed', reason: 'write_error', at: '2026-01-02T00:00:00Z' },
      ],
      archived_total: 41,
      truncated: true,
    });
  });

  it('shows the last failures with their reason and detail', async () => {
    render(<BookOutcomesSection bookId="b1" stage={null} onStageChange={() => {}} />);
    expect(await screen.findByText(/Batcave.m4b: disk full/)).toBeInTheDocument();
    expect(screen.getAllByTestId('outcome-row')[0]).toHaveTextContent(
      'Write tags failed (write_error)'
    );
  });

  it('loads the folded older entries only on "Show older (N)"', async () => {
    const user = userEvent.setup();
    render(<BookOutcomesSection bookId="b1" stage={null} onStageChange={() => {}} />);
    const btn = await screen.findByRole('button', { name: 'Show older (41)' });
    expect(api.getBookOutcomesArchived).not.toHaveBeenCalled();
    await user.click(btn);
    await waitFor(() =>
      expect(api.getBookOutcomesArchived).toHaveBeenCalledWith('b1', 'tag_write')
    );
    expect(await screen.findByText(/Showing the newest 1 of 41/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Show older (41)' })).toBeNull();
  });

  it('narrows to a stage from the chips and passes the stage to the server', async () => {
    const user = userEvent.setup();
    const onStageChange = vi.fn();
    render(<BookOutcomesSection bookId="b1" stage="tag_write" onStageChange={onStageChange} />);
    await screen.findByTestId('book-outcomes');
    expect(api.getBookOutcomes).toHaveBeenCalledWith('b1', 'tag_write');
    await user.click(screen.getByRole('button', { name: 'All stages' }));
    expect(onStageChange).toHaveBeenCalledWith(null);
  });

  it('reports a failed load instead of an empty history', async () => {
    vi.mocked(api.getBookOutcomes).mockRejectedValue(new Error('503 unavailable'));
    render(<BookOutcomesSection bookId="b1" stage={null} onStageChange={() => {}} />);
    expect(await screen.findByText('503 unavailable')).toBeInTheDocument();
  });

  it('parses ?stage= values', () => {
    expect(parseOutcomeStage('rename')).toBe('rename');
    expect(parseOutcomeStage('bogus')).toBeNull();
    expect(parseOutcomeStage(null)).toBeNull();
  });
});
