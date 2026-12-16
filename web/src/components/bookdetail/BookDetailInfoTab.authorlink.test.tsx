// file: web/src/components/bookdetail/BookDetailInfoTab.authorlink.test.tsx
// guid: 6b0c4a12-9f7d-4e35-8c61-2a0d9e4f7b58

import { describe, it, expect, vi, beforeEach } from 'vitest';
import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Routes, Route, useParams } from 'react-router';
import { renderWithProviders } from '../../test/renderWithProviders';
import { BookDetailInfoTab } from './BookDetailInfoTab';
import { pagePaths } from '../../lib/pagePaths';

vi.mock('../../services/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../services/api')>()),
  getBookRating: vi.fn().mockResolvedValue(null),
  setBookRating: vi.fn(),
  getCoverText: vi.fn().mockResolvedValue({ book_id: '', images: [] }),
}));

// A book with two credited authors, both carrying ids: the fixture has to be
// non-empty AND id-bearing, because the whole point of the change is that the
// id is what makes the name clickable.
const bookWithIds = {
  id: '01ABC',
  title: 'Good Omens',
  authors: [
    { id: 7, name: 'Terry Pratchett', role: 'author', position: 0 },
    { id: 9, name: 'Neil Gaiman', role: 'author', position: 1 },
  ],
  author_name: 'Terry Pratchett & Neil Gaiman',
};

// The legacy shape: a name string and no id anywhere.
const bookWithoutIds = {
  id: '01DEF',
  title: 'Anonymous Work',
  author_name: 'Someone Uncredited',
};

// Renders WHICH author was opened. MemoryRouter never touches
// window.location, so asserting on `location.pathname` is vacuous — it is
// always "/" and a `not.toBe('/authors/7')` check passes no matter which link
// was clicked. Reading the route param is the only way this test can observe
// the difference between the two authors.
function OpenedAuthor() {
  const { id } = useParams<{ id: string }>();
  return <div>Author page {id}</div>;
}

function renderTab(book: Record<string, unknown>) {
  return renderWithProviders(
    <Routes>
      <Route
        path={`${pagePaths.library}/:id`}
        element={
          <BookDetailInfoTab
            /* eslint-disable-next-line @typescript-eslint/no-explicit-any */
            book={book as any}
            bookId={book.id as string}
            singleSelectedId={null}
            segmentTags={null}
            segmentTagsLoading={false}
            detailedTags={[]}
            toast={vi.fn()}
          />
        }
      />
      <Route path={`${pagePaths.authors}/:id`} element={<OpenedAuthor />} />
    </Routes>,
    { initialEntries: [`${pagePaths.library}/${book.id as string}`] }
  );
}

describe('BookDetailInfoTab author link', () => {
  beforeEach(() => vi.clearAllMocks());

  // Role queries are 'link', not 'button': TASK-166 deliberately turned these
  // onClick buttons into real anchors. A leftover 'button' query in the
  // negative case below would pass vacuously, since nothing is a button now.
  it('renders each credited author as its own real link to that author', async () => {
    const user = userEvent.setup();
    renderTab(bookWithIds);

    const pratchett = await screen.findByRole('link', { name: 'Terry Pratchett' });
    expect(pratchett).toHaveAttribute('href', `${pagePaths.authors}/7`);
    expect(screen.getByRole('link', { name: 'Neil Gaiman' })).toHaveAttribute('href', `${pagePaths.authors}/9`);

    await user.click(pratchett);
    await waitFor(() => expect(screen.getByText('Author page 7')).toBeInTheDocument());
  });

  it('navigates to the SECOND author, not always the first', async () => {
    const user = userEvent.setup();
    renderTab(bookWithIds);

    await user.click(await screen.findByRole('link', { name: 'Neil Gaiman' }));
    // Asserts the id that actually reached the route. A handler hardcoded to
    // the first author renders "Author page 7" here and fails.
    await waitFor(() => expect(screen.getByText('Author page 9')).toBeInTheDocument());
    expect(screen.queryByText('Author page 7')).toBeNull();
  });

  it('leaves the author as plain text when no id is available', async () => {
    renderTab(bookWithoutIds);

    expect(await screen.findByText('Someone Uncredited')).toBeInTheDocument();
    // A control that looks clickable but leads nowhere is worse than text.
    expect(screen.queryByRole('link', { name: 'Someone Uncredited' })).toBeNull();
  });

  it('links a single credited author', async () => {
    renderTab({
      id: '01GHI',
      title: 'The Dispossessed',
      authors: [{ id: 3, name: 'Ursula K. Le Guin', role: 'author', position: 0 }],
    });

    expect(await screen.findByRole('link', { name: 'Ursula K. Le Guin' })).toHaveAttribute(
      'href',
      `${pagePaths.authors}/3`
    );
  });
});
