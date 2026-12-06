// file: web/src/mobile/MobileApp.test.tsx
// version: 1.0.0
// guid: 7a2d9e14-5c38-4f6b-8e01-3b9c4d6f2a57
// last-edited: 2026-12-06

import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import * as api from '../services/api';
import type { DedupCandidate, OperationV2, ReviewItem } from '../services/api';
import MobileApp from './MobileApp';
import { sortOps } from './ops';
import { activeTab, isMobilePath } from './paths';

vi.mock('../services/api');

function renderAt(path: string) {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/m/*" element={<MobileApp />} />
      </Routes>
    </MemoryRouter>
  );
}

const op = (o: Partial<OperationV2>): OperationV2 =>
  ({ id: 'x', def_id: 'd', display_name: 'D', status: 'completed', queued_at: '2026-12-06T00:00:00Z', ...o }) as OperationV2;

describe('mobile paths', () => {
  it('recognises /m and only /m', () => {
    expect(isMobilePath('/m')).toBe(true);
    expect(isMobilePath('/m/review')).toBe(true);
    expect(isMobilePath('/maintenance')).toBe(false);
    expect(isMobilePath('/library')).toBe(false);
  });

  it('highlights the tab owning the path, Home for a book page', () => {
    expect(activeTab('/m')).toBe('/m');
    expect(activeTab('/m/dupes')).toBe('/m/dupes');
    expect(activeTab('/m/book/abc')).toBe('/m');
  });
});

describe('sortOps', () => {
  it('puts running, then queued, then newest first', () => {
    const sorted = sortOps([
      op({ id: 'old', completed_at: '2026-12-01T00:00:00Z' }),
      op({ id: 'q', status: 'queued' }),
      op({ id: 'new', completed_at: '2026-12-05T00:00:00Z' }),
      op({ id: 'r', status: 'running' }),
    ]);
    expect(sorted.map((o) => o.id)).toEqual(['r', 'q', 'new', 'old']);
  });
});

describe('MobileApp', () => {
  beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(api.getReviewCount).mockResolvedValue({ count: 7, by_kind: {}, applying: 0, needs_attention: 2 });
    vi.mocked(api.getDedupStats).mockResolvedValue({
      stats: [
        { entity_type: 'book', layer: 'exact', status: 'pending', count: 3 },
        { entity_type: 'book', layer: 'embedding', status: 'pending', count: 5 },
        { entity_type: 'author', layer: 'exact', status: 'pending', count: 99 },
      ],
    });
    vi.mocked(api.getOperationTimeline).mockResolvedValue([op({ status: 'running' })]);
  });

  it('shows counts on Home', async () => {
    renderAt('/m');
    expect(await screen.findByText('7')).toBeInTheDocument();
    expect(await screen.findByText('2 need attention')).toBeInTheDocument();
    // Book pairs only: 3 + 5, not the author row.
    expect(await screen.findByText('8')).toBeInTheDocument();
    expect(await screen.findByText('1')).toBeInTheDocument();
  });

  it('approves a review item with its updated_at', async () => {
    const item: ReviewItem = {
      id: 'r1',
      kind: 'regroup.multidisc',
      dedup_key: 'k',
      folder_ref: '/books/x',
      status: 'pending',
      summary: 'Two discs of one book',
      payload: JSON.stringify({ action: 'separate' }),
      created_at: '2026-12-01T00:00:00Z',
      updated_at: '2026-12-02T00:00:00Z',
    };
    vi.mocked(api.getReviewItems).mockResolvedValue({ items: [item], count: 1, limit: 25, offset: 0, total: 1 });
    vi.mocked(api.approveReviewItem).mockResolvedValue({ item });
    renderAt('/m/review');
    expect(await screen.findByText('Two discs of one book')).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Approve' }));
    await waitFor(() => expect(api.approveReviewItem).toHaveBeenCalled());
    const [id, , ifUpdatedAt] = vi.mocked(api.approveReviewItem).mock.calls[0];
    expect(id).toBe('r1');
    expect(ifUpdatedAt).toBe('2026-12-02T00:00:00Z');
  });

  it('confirms before linking a dedup pair, keeping the chosen side', async () => {
    const pair = {
      id: 42,
      entity_type: 'book',
      entity_a_id: 'A1',
      entity_b_id: 'B1',
      layer: 'exact',
      status: 'pending',
      created_at: '',
      updated_at: '',
      book_a: { id: 'A1', title: 'Book A', file_path: '/a' },
      book_b: { id: 'B1', title: 'Book B', file_path: '/b' },
    } as DedupCandidate;
    vi.mocked(api.getDedupCandidates).mockResolvedValue({ candidates: [pair], total: 1 });
    vi.mocked(api.linkDedupCandidate).mockResolvedValue();
    renderAt('/m/dupes');
    await userEvent.click(await screen.findByRole('button', { name: 'Keep B' }));
    expect(api.linkDedupCandidate).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole('button', { name: 'Link' }));
    await waitFor(() => expect(api.linkDedupCandidate).toHaveBeenCalledWith(42, 'B1'));
  });
});
