// file: web/src/pages/ChapterReview.test.tsx
// guid: 4ca6c9c1-e461-42ff-9629-f99729f1f663

import { beforeEach, describe, expect, it, vi } from 'vitest';
import { screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useLocation } from 'react-router';
import { renderWithProviders } from '../test/renderWithProviders';
import * as api from '../services/api';
import ChapterReview from './ChapterReview';

vi.mock('../services/api', async (orig) => ({
  ...(await orig<typeof import('../services/api')>()),
  getChapterReview: vi.fn(),
  getReviewItems: vi.fn(),
  rejectReviewItem: vi.fn(),
}));

const row = (over: Partial<api.ChapterReviewRow> = {}): api.ChapterReviewRow => ({
  book_id: 'b1',
  title: 'Gotham by Gaslight',
  author: 'Alfred Pennyworth',
  reasons: ['synthesized'],
  stored_source: 'none',
  effective_source: 'synthesized',
  stored_chapter_count: 0,
  stored_end_sec: 0,
  file_count: 12,
  duration_sec: 36000,
  ...over,
});

const refused = row({
  book_id: 'b2',
  title: 'The Long Halloween',
  reasons: ['synthesized', 'refused'],
  refusal: {
    review_item_id: 'r1',
    attempted_source: 'detected',
    reason: 'boundary_match_below_threshold',
  },
});

function serve(items: api.ChapterReviewRow[], total = items.length) {
  vi.mocked(api.getChapterReview).mockResolvedValue({
    items,
    total,
    counts: { synthesized: total, refused: 1 },
  });
}

function Probe() {
  return <div data-testid="loc">{useLocation().search}</div>;
}

const open = (search = '') =>
  renderWithProviders(
    <>
      <ChapterReview />
      <Probe />
    </>,
    { initialEntries: [`/chapters${search}`] }
  );

const lastQuery = () => vi.mocked(api.getChapterReview).mock.lastCall?.[0];

describe('ChapterReview', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    serve([row(), refused], 120);
  });

  it('lists books with why each is listed, linking to the book', async () => {
    open();
    const link = await screen.findByRole('link', { name: 'Gotham by Gaslight' });
    expect(link).toHaveAttribute('href', '/books/library/b1');
    const tr = link.closest('tr')!;
    expect(within(tr).getByText('One per file')).toBeInTheDocument();
    expect(within(tr).getByText('12')).toBeInTheDocument();
    expect(within(tr).getByText('10h 0m')).toBeInTheDocument();
  });

  it('shows the view a pasted link names', async () => {
    open('?reason=refused&files=multi&q=bat&sort=duration&order=desc&page=2');
    await screen.findByText('Gotham by Gaslight');
    expect(lastQuery()).toEqual({
      reason: 'refused',
      files: 'multi',
      search: 'bat',
      sort: 'duration',
      order: 'desc',
      limit: 50,
      offset: 50,
    });
  });

  it('ignores values the server would refuse', async () => {
    open('?reason=joker&files=9&sort=mood&page=-3');
    await screen.findByText('Gotham by Gaslight');
    expect(lastQuery()).toEqual({ sort: 'title', order: 'asc', limit: 50, offset: 0, search: '' });
  });

  it('a reason chip filters, goes back to page 1 and is in the address', async () => {
    open('?page=2');
    await userEvent.click(await screen.findByRole('button', { name: /Refused.*1/ }));
    await waitFor(() => expect(screen.getByTestId('loc')).toHaveTextContent('?reason=refused'));
    expect(screen.getByTestId('loc')).not.toHaveTextContent('page');
    await waitFor(() => expect(lastQuery()).toMatchObject({ reason: 'refused', offset: 0 }));
  });

  it('steps back to the last page when the asked page is past the end', async () => {
    vi.mocked(api.getChapterReview).mockResolvedValueOnce({ items: [], total: 60, counts: {} });
    open('?page=9');
    await waitFor(() => expect(screen.getByTestId('loc')).toHaveTextContent('?page=2'));
  });

  it('shows the refused chapters and keeps the current ones on request', async () => {
    vi.mocked(api.getReviewItems).mockResolvedValue({
      items: [
        {
          id: 'r1',
          payload: JSON.stringify({
            boundaries: [{ title: 'Holiday', start_sec: 61, score: 0.4 }],
          }),
        } as api.ReviewItem,
      ],
      count: 1,
      limit: 1,
      offset: 0,
      total: 1,
    });
    vi.mocked(api.rejectReviewItem).mockResolvedValue({} as api.ReviewItem);
    open();
    await userEvent.click(
      await screen.findByRole('button', { name: /Refused chapters of The Long Halloween/ })
    );
    expect(await screen.findByText(/Holiday/)).toBeInTheDocument();
    expect(screen.getByText(/boundary match below threshold/)).toBeInTheDocument();

    await userEvent.click(screen.getByRole('button', { name: 'Keep the current chapters' }));
    await waitFor(() => expect(api.rejectReviewItem).toHaveBeenCalledWith('r1'));
    await waitFor(() => expect(api.getChapterReview).toHaveBeenCalledTimes(2));
  });

  it('says when nothing matches, and shows a failed read as an error', async () => {
    serve([]);
    const { unmount } = open();
    expect(await screen.findByText(/No books/)).toBeInTheDocument();
    unmount();
    vi.mocked(api.getChapterReview).mockRejectedValue(new Error('the index is away'));
    open();
    expect(await screen.findByText('the index is away')).toBeInTheDocument();
  });
});
