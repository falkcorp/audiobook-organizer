// file: web/src/mobile/MobileApp.test.tsx
// guid: 7a2d9e14-5c38-4f6b-8e01-3b9c4d6f2a57

import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import * as api from '../services/api';
import type { CandidateResult, DedupCandidate, OperationV2, ReviewItem, ReviewPageResponse } from '../services/api';
import { pagePaths } from '../lib/pagePaths';
import MobileApp from './MobileApp';
import { sortOps } from './ops';
import { activeTab, isMobilePath, isTabRoot, MOBILE_BASE } from './paths';
import { applyQueueParams, compareRows, refusalText } from './applyQueue';

vi.mock('../services/api');

function renderAt(path: string) {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path={`${MOBILE_BASE}/*`} element={<MobileApp />} />
      </Routes>
    </MemoryRouter>
  );
}

const op = (o: Partial<OperationV2>): OperationV2 =>
  ({
    id: 'x',
    def_id: 'd',
    display_name: 'D',
    status: 'completed',
    queued_at: '2026-12-06T00:00:00Z',
    ...o,
  }) as OperationV2;

describe('mobile paths', () => {
  it('recognises the mobile base and only the mobile base', () => {
    expect(MOBILE_BASE).toBe('/books/m');
    expect(isMobilePath(MOBILE_BASE)).toBe(true);
    expect(isMobilePath(`${MOBILE_BASE}/review`)).toBe(true);
    expect(isMobilePath(`${MOBILE_BASE}aintenance`)).toBe(false);
    expect(isMobilePath('/m')).toBe(false);
    expect(isMobilePath(pagePaths.library)).toBe(false);
  });

  it('highlights the tab owning the path, Home for a book page', () => {
    expect(activeTab(MOBILE_BASE)).toBe(MOBILE_BASE);
    expect(activeTab(`${MOBILE_BASE}/dupes`)).toBe(`${MOBILE_BASE}/dupes`);
    expect(activeTab(`${MOBILE_BASE}/book/abc`)).toBe(MOBILE_BASE);
    expect(activeTab(`${MOBILE_BASE}/apply`)).toBe(`${MOBILE_BASE}/apply`);
  });

  it('knows which paths are tab roots', () => {
    expect(isTabRoot(MOBILE_BASE)).toBe(true);
    expect(isTabRoot(`${MOBILE_BASE}/apply/`)).toBe(true);
    expect(isTabRoot(`${MOBILE_BASE}/book/abc`)).toBe(false);
  });
});

const matched = (id: string, o: Partial<CandidateResult> = {}): CandidateResult => ({
  book: { id, title: `Old ${id}`, author: 'Someone', file_path: `/lib/${id}`, duration_seconds: 36000 },
  candidate: {
    title: `New ${id}`,
    author: 'Someone',
    narrator: 'Reader',
    source: 'audible',
    score: 97,
    asin: `B0${id}`,
    duration_sec: 36000,
  },
  candidate_hash: `h-${id}`,
  status: 'matched',
  ...o,
});

const page = (results: CandidateResult[], total = results.length): ReviewPageResponse =>
  ({ results, total_count: total, offset: 0, limit: 15, generation: 'g', facets: {} }) as ReviewPageResponse;

describe('applyQueue', () => {
  it('asks only for whole-book matches, best first', () => {
    const p = applyQueueParams(['s'], ['a'], 5);
    expect(p).toMatchObject({
      hide_runtime: true,
      hide_multi_book: true,
      hide_applied: true,
      sort: 'confidence',
      skipped: ['s'],
      applying: ['a'],
      limit: 5,
    });
  });

  it('marks the fields the match would change', () => {
    const rows = compareRows(matched('1'));
    expect(rows.find((r) => r.label === 'Title')?.changed).toBe(true);
    expect(rows.find((r) => r.label === 'Author')?.changed).toBe(false);
    expect(rows.find((r) => r.label === 'Narrator')).toMatchObject({ current: '', changed: true });
  });

  it('compares the series name and the book number as separate rows', () => {
    const base = matched('1');
    const rows = compareRows({
      ...base,
      book: { ...base.book, series: 'Mistborn', series_position: '2' },
      candidate: { ...base.candidate!, series: 'Mistborn', series_position: '3' },
    });
    expect(rows.find((r) => r.label === 'Series')).toMatchObject({ current: 'Mistborn', changed: false });
    expect(rows.find((r) => r.label === 'Book #')).toMatchObject({ current: '2', candidate: '3', changed: true });
  });

  it('names a gate refusal in words', () => {
    expect(refusalText({ reason: 'gate_refused', detail: 'partial_book' })).toBe('this is only part of a book');
    expect(refusalText({ reason: 'gate_refused', detail: 'new_code' })).toBe('new code');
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
    vi.mocked(api.getReviewCount).mockResolvedValue({
      count: 7,
      by_kind: {},
      applying: 0,
      needs_attention: 2,
    });
    vi.mocked(api.getDedupStats).mockResolvedValue({
      stats: [
        { entity_type: 'book', layer: 'exact', status: 'pending', count: 3 },
        { entity_type: 'book', layer: 'embedding', status: 'pending', count: 5 },
        { entity_type: 'author', layer: 'exact', status: 'pending', count: 99 },
      ],
    });
    vi.mocked(api.getOperationTimeline).mockResolvedValue([op({ status: 'running' })]);
    vi.mocked(api.getReviewPage).mockResolvedValue(page([], 42));
  });

  it('shows counts on Home', async () => {
    renderAt(MOBILE_BASE);
    expect(await screen.findByText('42')).toBeInTheDocument();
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
    vi.mocked(api.getReviewItems).mockResolvedValue({
      items: [item],
      count: 1,
      limit: 25,
      offset: 0,
      total: 1,
    });
    vi.mocked(api.approveReviewItem).mockResolvedValue({ item });
    renderAt(`${MOBILE_BASE}/review`);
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
    vi.mocked(api.linkDedupCandidate).mockResolvedValue(null);
    renderAt(`${MOBILE_BASE}/dupes`);
    await userEvent.click(await screen.findByRole('button', { name: 'Keep B' }));
    expect(api.linkDedupCandidate).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole('button', { name: 'Link' }));
    await waitFor(() => expect(api.linkDedupCandidate).toHaveBeenCalledWith(42, 'B1'));
  });

  it('applies the shown match with a row pin and moves to the next book', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(page([matched('1'), matched('2')]));
    vi.mocked(api.batchApplyFromCache).mockResolvedValue({ op_id: 'op1', requested: 1, write_back: true });
    vi.mocked(api.pollOperationV2).mockResolvedValue(op({ id: 'op1', status: 'completed' }));
    vi.mocked(api.getBookOutcomes).mockResolvedValue({
      latest: { candidate_apply: { stage: 'candidate_apply', result: 'ok', at: '2999-01-01T00:00:00Z' } },
      recent_failures: [],
      archive: {},
    });
    renderAt(`${MOBILE_BASE}/apply`);
    expect(await screen.findByText('Old 1')).toBeInTheDocument();
    await userEvent.click(screen.getAllByRole('button', { name: 'Apply' })[0]);
    await waitFor(() => expect(api.batchApplyFromCache).toHaveBeenCalled());
    const [ids, writeBack, pins] = vi.mocked(api.batchApplyFromCache).mock.calls[0];
    expect(ids).toEqual(['1']);
    expect(writeBack).toBeUndefined();
    expect(pins?.['1']).toMatchObject({ origin: 'row', content_hash: 'h-1', title: 'New 1', asin: 'B01' });
    expect(await screen.findByText('Old 2')).toBeInTheDocument();
    expect(await screen.findByText(/— applied/)).toBeInTheDocument();
  });

  it('reports a gate refusal in words', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(page([matched('1')]));
    vi.mocked(api.batchApplyFromCache).mockResolvedValue({ op_id: 'op1', requested: 1, write_back: true });
    vi.mocked(api.pollOperationV2).mockResolvedValue(op({ id: 'op1', status: 'completed' }));
    vi.mocked(api.getBookOutcomes).mockResolvedValue({
      latest: {
        candidate_apply: {
          stage: 'candidate_apply',
          result: 'failed',
          reason: 'gate_refused',
          detail: 'runtime_mismatch',
          at: '2999-01-01T00:00:00Z',
        },
      },
      recent_failures: [],
      archive: {},
    });
    renderAt(`${MOBILE_BASE}/apply`);
    await screen.findAllByText('Old 1');
    await userEvent.click(screen.getAllByRole('button', { name: 'Apply' })[0]);
    expect(await screen.findByText(/length doesn't match/)).toBeInTheDocument();
  });

  it('shows the current and match covers, each opening full screen on tap', async () => {
    const r = matched('1');
    vi.mocked(api.getReviewPage).mockResolvedValue(
      page([
        {
          ...r,
          book: { ...r.book, cover_url: '/api/v1/covers/1.jpg' },
          candidate: { ...r.candidate!, cover_url: 'https://m.media-amazon.com/images/I/51abc._SL500_.jpg' },
        },
      ])
    );
    renderAt(`${MOBILE_BASE}/apply`);
    await userEvent.click(await screen.findByRole('button', { name: 'Enlarge Match cover of New 1' }));
    const big = await screen.findByRole('img', { name: 'Match cover of New 1' });
    expect(big).toHaveAttribute('src', 'https://m.media-amazon.com/images/I/51abc.jpg');
    await userEvent.click(screen.getByRole('button', { name: 'Close cover' }));
    await waitFor(() => expect(screen.queryByRole('img', { name: 'Match cover of New 1' })).not.toBeInTheDocument());
    await userEvent.click(screen.getByRole('button', { name: 'Enlarge Current cover of New 1' }));
    expect(await screen.findByRole('img', { name: 'Current cover of New 1' })).toHaveAttribute(
      'src',
      '/api/v1/covers/1.jpg'
    );
  });

  it('skips a book without applying it', async () => {
    vi.mocked(api.getReviewPage).mockResolvedValue(page([matched('1'), matched('2')]));
    renderAt(`${MOBILE_BASE}/apply`);
    await userEvent.click(await screen.findByRole('button', { name: 'Skip' }));
    expect(await screen.findByText('Old 2')).toBeInTheDocument();
    expect(api.batchApplyFromCache).not.toHaveBeenCalled();
    await waitFor(() =>
      expect(vi.mocked(api.getReviewPage).mock.calls.some(([p]) => p.skipped?.includes('1'))).toBe(true)
    );
  });

  it('shows a back button below a tab root and none on a tab', async () => {
    vi.mocked(api.getBook).mockResolvedValue({ id: 'b1', title: 'A Book' } as Awaited<ReturnType<typeof api.getBook>>);
    renderAt(`${MOBILE_BASE}/book/b1`);
    expect(await screen.findByText('A Book')).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Back' }));
    // A cold deep link has no history of ours: Back goes up to the owning tab.
    expect(await screen.findByText('Metadata to apply')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Back' })).not.toBeInTheDocument();
  });

  it('Other matches opens the book with its matches already listed', async () => {
    vi.mocked(api.getBook).mockResolvedValue({ id: 'b1', title: 'A Book' } as Awaited<ReturnType<typeof api.getBook>>);
    vi.mocked(api.searchMetadataForBook).mockResolvedValue({
      results: [{ title: 'A Book (Unabridged)', source: 'audible', score: 90 }],
    } as unknown as Awaited<ReturnType<typeof api.searchMetadataForBook>>);
    renderAt(`${MOBILE_BASE}/book/b1?search=1`);
    expect(await screen.findByText('A Book (Unabridged)')).toBeInTheDocument();
    expect(api.searchMetadataForBook).toHaveBeenCalledWith('b1', undefined);
  });

  it('a plain book link does not search until asked', async () => {
    vi.mocked(api.getBook).mockResolvedValue({ id: 'b1', title: 'A Book' } as Awaited<ReturnType<typeof api.getBook>>);
    renderAt(`${MOBILE_BASE}/book/b1`);
    expect(await screen.findByText('A Book')).toBeInTheDocument();
    expect(api.searchMetadataForBook).not.toHaveBeenCalled();
  });

  it('names the rule behind an exact pair and warns when runtimes differ', async () => {
    const pair = {
      id: 7,
      entity_type: 'book',
      entity_a_id: 'A1',
      entity_b_id: 'B1',
      layer: 'exact',
      similarity: 1,
      status: 'pending',
      created_at: '',
      updated_at: '',
      score_breakdown: {
        score: 0,
        signals: [{ kind: 'exact_rule', rule: 'title_author', confidence: 0, raw: 0 }],
      },
      book_a: { id: 'A1', title: 'The Long Way Home', duration: 54260, file_path: '/a' },
      book_b: { id: 'B1', title: 'The Long Way Home', duration: 27130, file_path: '/b' },
    } as unknown as DedupCandidate;
    vi.mocked(api.getDedupCandidates).mockResolvedValue({ candidates: [pair], total: 1 });
    renderAt(`${MOBILE_BASE}/dupes`);
    expect(await screen.findByText('Same author and title')).toBeInTheDocument();
    expect(screen.queryByText('100%')).not.toBeInTheDocument();
    expect(screen.queryByText('exact')).not.toBeInTheDocument();
    expect(screen.getByText(/A runs 15h 4m, exactly 2x B's 7h 32m/)).toBeInTheDocument();
    expect(screen.getByText(/Same author and same title/)).toBeInTheDocument();
  });
});
