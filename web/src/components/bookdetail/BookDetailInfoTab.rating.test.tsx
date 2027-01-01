// file: web/src/components/bookdetail/BookDetailInfoTab.rating.test.tsx
// guid: 17fa378b-b10d-4d92-9747-672cb403bbae

import { describe, it, expect, vi, beforeEach } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';
import { renderWithProviders } from '../../test/renderWithProviders';
import { BookDetailInfoTab } from './BookDetailInfoTab';
import * as api from '../../services/api';

vi.mock('../../services/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../services/api')>()),
  getBookRating: vi.fn(),
  patchAudiobookRating: vi.fn(),
  getCoverText: vi.fn().mockResolvedValue({ book_id: '', images: [] }),
}));

const get = vi.mocked(api.getBookRating);
const patch = vi.mocked(api.patchAudiobookRating);

// The book carries the old shared rating: the page must not show it.
const book = { id: 'b1', title: 'Good Omens', user_rating_overall: 1 };

const show = () =>
  renderWithProviders(
    <BookDetailInfoTab
      /* eslint-disable-next-line @typescript-eslint/no-explicit-any */
      book={book as any}
      bookId="b1"
      singleSelectedId={null}
      segmentTags={null}
      segmentTagsLoading={false}
      detailedTags={[]}
      toast={vi.fn()}
    />
  );

const star = (part: string, value: string) =>
  document.querySelector<HTMLInputElement>(`input[name="rating-${part}"][value="${value}"]`)!;

describe("a person's own rating", () => {
  beforeEach(() => {
    get.mockReset();
    patch.mockReset().mockResolvedValue(null);
  });

  it('shows the rating of the person, not one on the book', async () => {
    get.mockResolvedValue({ overall: 4.5, notes: 'Loved it' });
    show();
    expect(await screen.findByText('4.5 / 5')).toBeInTheDocument();
    expect(screen.getByDisplayValue('Loved it')).toBeInTheDocument();
    expect(screen.queryByText('1.0 / 5')).not.toBeInTheDocument();
  });

  it('saves only the parts that changed, together', async () => {
    get.mockResolvedValue({ overall: 4, story: 3 });
    show();
    await screen.findByText('4.0 / 5');
    fireEvent.click(star('overall', '5'));
    fireEvent.click(star('performance', '2'));
    fireEvent.blur(screen.getByPlaceholderText(/Your thoughts/));
    await waitFor(() => expect(patch).toHaveBeenCalledWith('b1', { overall: 5, performance: 2 }));
    expect(patch).toHaveBeenCalledTimes(1);
  });

  it('saves what is waiting when the page closes', async () => {
    get.mockResolvedValue(null);
    const { unmount } = show();
    await waitFor(() => expect(star('story', '3')).toBeEnabled());
    fireEvent.click(star('story', '3'));
    unmount();
    expect(patch).toHaveBeenCalledWith('b1', { story: 3 });
  });

  it('cannot be changed when it did not load', async () => {
    get.mockRejectedValue(new Error('down'));
    show();
    expect(await screen.findByText(/could not be loaded/)).toBeInTheDocument();
    expect(star('overall', '5')).toBeDisabled();
  });
});
