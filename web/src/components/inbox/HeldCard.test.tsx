// file: web/src/components/inbox/HeldCard.test.tsx
// guid: af65f4e7-36a7-489e-ae90-276eb1178fd8

import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { beforeEach, expect, it, vi } from 'vitest';
import * as api from '../../services/api';
import type { HeldImport, HeldPage } from '../../services/api';
import { useReviewStore } from '../../stores/useReviewStore';
import { InboxView } from './InboxView';

vi.mock('../../services/api');
vi.mock('../../hooks/useLibraryPermission', () => ({ useHasPermission: () => true }));

const held = (id: string, o: Partial<HeldImport> = {}): HeldImport => ({
  id,
  folder: `/in/${id}`,
  book_id: '',
  title: `Folder ${id}`,
  author: '',
  notes: [{ kind: 'maybe_new', reason: 'the same length', files: ['a.mp3'], file_count: 3, books: [{ id: 'b1', title: 'Hush', trashed: true }] }],
  since: '2026-12-01T00:00:00Z',
  last_tried: '2026-12-02T00:00:00Z',
  ...o,
});
const page = (items: HeldImport[], waiting = 0): HeldPage => ({ items, total: items.length, needs: items.length, waiting });
const summary = (actionable: number) => ({
  sections: [{ id: 'held', state: 'ok' as const, actionable }],
  total_actionable: actionable,
  generated_at: '',
});

beforeEach(() => {
  vi.resetAllMocks();
  useReviewStore.setState({ summary: undefined, summaryError: undefined, count: 0 });
});

const show = (focus?: 'held') =>
  render(
    <MemoryRouter>
      <InboxView focus={focus} />
    </MemoryRouter>
  );

it('says why the files are held, names them and the book, and hides an entry', async () => {
  vi.mocked(api.getReviewSummary).mockResolvedValue(summary(1));
  vi.mocked(api.listHeldImports).mockResolvedValue(page([held('x')]));
  vi.mocked(api.dismissHeldImport).mockResolvedValue();
  show();
  const card = await screen.findByTestId('held-card-x');
  expect(card).toHaveTextContent(/may be new. \(the same length\)/);
  expect(card).toHaveTextContent('a.mp3 and 2 more');
  expect(card).toHaveTextContent('Hush (in the trash)');
  await userEvent.click(screen.getByRole('button', { name: 'Hide' }));
  await waitFor(() => expect(api.dismissHeldImport).toHaveBeenCalledWith('x'));
  expect(await screen.findByText(/is hidden here until/)).toBeInTheDocument();
});

it('says a new book needs metadata first', async () => {
  vi.mocked(api.getReviewSummary).mockResolvedValue(summary(1));
  const notes: HeldImport['notes'] = [
    { kind: 'needs_metadata', reason: '', files: null, file_count: 0, books: [{ id: 'b2', title: 'Knightfall', trashed: false }] },
  ];
  vi.mocked(api.listHeldImports).mockResolvedValue(page([held('m', { folder: '', book_id: 'b2', notes })]));
  show();
  const card = await screen.findByTestId('held-card-m');
  expect(card).toHaveTextContent(/needs metadata first/);
  expect(card).toHaveTextContent('Knightfall');
});

it('is shown from a link with nothing to decide, and lists the downloads', async () => {
  vi.mocked(api.getReviewSummary).mockResolvedValue(summary(0));
  vi.mocked(api.listHeldImports).mockImplementation(async (o) =>
    o?.show === 'waiting'
      ? page([held('d', { notes: [{ kind: 'downloading', reason: '', files: null, file_count: 0, books: [] }] })], 1)
      : page([], 1)
  );
  show('held');
  await userEvent.click(await screen.findByRole('button', { name: /Show 1 still downloading/ }));
  const card = await screen.findByTestId('held-card-d');
  expect(card).toHaveTextContent(/download is not finished/);
  expect(screen.queryByRole('button', { name: 'Hide' })).not.toBeInTheDocument();
});
