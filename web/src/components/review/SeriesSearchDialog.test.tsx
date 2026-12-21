// file: web/src/components/review/SeriesSearchDialog.test.tsx
// guid: f9d3f118-9c53-41da-8b8e-6af726ca8a19

import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import * as api from '../../services/api';
import { SeriesSearchDialog } from './SeriesSearchDialog';
import { volumeNumber, runtimeWarning } from './seriesAssignment';

vi.mock('../../services/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../services/api')>()),
  getBooksByIds: vi.fn(),
  searchMetadataForBook: vi.fn(),
  batchApplyFromCache: vi.fn(),
}));

describe('Series search', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });
  it.each([
    ['Shadow Slave Volume 7 The Tomb of Ariel', 7],
    ['Book 2: Demon of Change', 2],
    ['Novella 0.5', 0.5],
    ['Vol. 7', 7],
    ['#7', 7],
    ['7 - Title', 7],
    ['Title', undefined],
  ] as const)('reads %s', (title, n) => expect(volumeNumber({ title })).toBe(n));
  it('prefers the fractional tag over the integer sequence and title', () => {
    expect(volumeNumber({ title: 'Book 2', series_position_raw: '1.5', series_sequence: 1 })).toBe(
      1.5
    );
  });
  it('warns beyond 20% and calls out multiples', () => {
    expect(runtimeWarning(120, 100)).toBe('');
    expect(runtimeWarning(79, 100)).toContain('20%');
    expect(runtimeWarning(200, 100)).toContain('several volumes');
  });
  async function open(positions: number[], asin?: string) {
    const books = positions.map((n, i) => ({
      id: String(i),
      title: 'Book ' + (i + 1),
      series_position: n,
      series_name: 'Shadow Slave',
      author_name: i === 0 ? 'Other' : 'Guiltythree',
      file_path: '',
      created_at: '',
      updated_at: '',
      asin: i === 0 ? asin : undefined,
    }));
    const results = books.map((_, i) => ({
      title: 'Volume ' + (i + 1),
      author: 'Guiltythree',
      series: 'Shadow Slave',
      series_position: String(i + 1),
      asin: 'A' + i,
      candidate_hash: 'hash' + i,
      source: 'Audible',
      score: 1,
    }));
    vi.mocked(api.getBooksByIds).mockResolvedValue(books);
    vi.mocked(api.searchMetadataForBook).mockResolvedValue({ results, query: 'Shadow Slave' });
    vi.mocked(api.batchApplyFromCache).mockResolvedValue({
      op_id: 'job',
      requested: books.length,
      write_back: true,
    });
    const onQueued = vi.fn();
    render(
      <SeriesSearchDialog
        ids={books.map((b) => b.id)}
        held={false}
        onClose={vi.fn()}
        onQueued={onQueued}
      />
    );
    await screen.findByDisplayValue('Shadow Slave');
    fireEvent.click(screen.getByRole('button', { name: 'Search' }));
    await screen.findAllByRole('combobox');
    return onQueued;
  }
  it('queues eight distinct owner picks with one browse and one job', async () => {
    const queued = await open([1, 2, 3, 4, 5, 6, 7, 8]);
    expect(api.searchMetadataForBook).toHaveBeenCalledTimes(1);
    expect(api.searchMetadataForBook).toHaveBeenCalledWith(
      '0',
      'Shadow Slave',
      'Guiltythree',
      undefined,
      undefined,
      undefined,
      undefined,
      { browse: true, seriesOnly: true }
    );
    fireEvent.click(screen.getByRole('button', { name: 'Apply (8)' }));
    await waitFor(() => expect(queued).toHaveBeenCalledTimes(1));
    expect(api.batchApplyFromCache).toHaveBeenCalledTimes(1);
    const [ids, , pins] = vi.mocked(api.batchApplyFromCache).mock.calls[0];
    expect(ids).toHaveLength(8);
    ids.forEach((id) =>
      expect(pins?.[id]).toMatchObject({
        origin: 'series',
        content_hash: 'hash' + id,
        series_pick: { asin: 'A' + id },
      })
    );
  });
  it('blocks both duplicates until a dropdown override resolves them', async () => {
    await open([1, 1]);
    expect(screen.getAllByText(/Same result/)).toHaveLength(2);
    expect(screen.getByRole('button', { name: 'Apply (0)' })).toBeDisabled();
    fireEvent.change(screen.getAllByRole('combobox')[1], { target: { value: '1' } });
    expect(screen.getByRole('button', { name: 'Apply (2)' })).toBeEnabled();
  });
  it('excludes conflicts and unmatched novellas', async () => {
    await open([1, 1.5, 3], 'OLD');
    expect(screen.getByText(/book ASIN OLD/)).toBeInTheDocument();
    expect(screen.getAllByRole('combobox')[1]).toHaveValue('-1');
    fireEvent.click(screen.getByRole('button', { name: 'Apply (1)' }));
    expect(vi.mocked(api.batchApplyFromCache).mock.calls[0][0]).toEqual(['2']);
  });
});
