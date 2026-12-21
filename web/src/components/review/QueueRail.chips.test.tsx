// file: web/src/components/review/QueueRail.chips.test.tsx
// guid: 5e1c7a93-2b48-4d06-9f3a-c8d1e0a47b62

import type { ComponentProps } from 'react';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { describe, expect, it, vi } from 'vitest';
import { QueueRail } from './QueueRail';
import { reviewLevelFilters, parseChipFilter, CHIP_FILTERS } from './lanes/useMetadataLane';
import { readReviewUrl } from './reviewUrl';

function rail(summary: Record<string, unknown>, onToggleChip = vi.fn()) {
  const props = {
    loading: false,
    rows: [],
    summary: {
      matched: 3,
      no_match: 0,
      errors: 0,
      total: 3,
      unreviewable: 0,
      stale: 0,
      ...summary,
    },
    sourceCounts: {},
    filters: { ...reviewLevelFilters('indepth'), titleFilter: '' },
    setFilters: vi.fn(),
    reviewLevel: 'indepth',
    setReviewLevel: vi.fn(),
    onToggleChip,
    page: 1,
    totalPages: 1,
    pageSize: 25,
    setPage: vi.fn(),
    setPageSize: vi.fn(),
    filteredCount: 3,
    rowState: () => undefined,
    isSelected: () => false,
    onToggleSelect: vi.fn(),
    onRefresh: vi.fn(),
  };
  render(
    <MemoryRouter>
      <QueueRail {...(props as unknown as ComponentProps<typeof QueueRail>)} />
    </MemoryRouter>
  );
  return onToggleChip;
}

describe('QueueRail outcome and scope chips', () => {
  it('shows the outside-view and failed chips and each one filters when clicked', async () => {
    const user = userEvent.setup();
    const toggle = rail({
      outside_view: 4,
      failed: { search: 2, apply: 1, files: 5 },
    });
    await user.click(screen.getByRole('button', { name: /4 outside the library view books/ }));
    await user.click(screen.getByRole('button', { name: /2 search-failed books/ }));
    await user.click(screen.getByRole('button', { name: /1 apply-failed books/ }));
    await user.click(screen.getByRole('button', { name: /5 file-write-failed books/ }));
    expect(toggle.mock.calls.map((c) => c[0])).toEqual([
      'outside_view',
      'failed_search',
      'failed_apply',
      'failed_files',
    ]);
  });

  it('hides a chip whose count is zero or absent (an older server)', () => {
    rail({ outside_view: 0, failed: { search: 0 } });
    expect(screen.queryByText(/outside library view/)).toBeNull();
    expect(screen.queryByText(/failed/)).toBeNull();
  });

  it('groups the chips by what they ask of the reviewer', () => {
    rail({ deferred: 2, failed: { apply: 1 }, unreviewable_by_cause: { no_candidates: 6 } });
    const needs = screen.getByRole('region', { name: 'Needs review' });
    expect(needs).toHaveTextContent('3 matched');
    expect(needs).toHaveTextContent('6 no candidates');
    expect(screen.getByRole('region', { name: 'Failed' })).toHaveTextContent('1 apply failed');
    const rest = screen.getByRole('region', { name: 'Waiting or done' });
    expect(rest).toHaveTextContent('2 deferred');
    expect(rest).toHaveTextContent('3 total');
  });

  it('leaves out the Failed group when nothing failed', () => {
    rail({});
    expect(screen.queryByRole('region', { name: 'Failed' })).toBeNull();
  });
});

describe('?chip= deep link', () => {
  it('parses every chip value and rejects anything else', () => {
    for (const c of CHIP_FILTERS) expect(parseChipFilter(c)).toBe(c);
    expect(parseChipFilter('bogus')).toBeNull();
    expect(parseChipFilter(null)).toBeNull();
  });

  it('is read for the metadata lane and a lane-less URL, not for other lanes', () => {
    expect(readReviewUrl(new URLSearchParams('chip=failed_files')).chip).toBe('failed_files');
    expect(readReviewUrl(new URLSearchParams('lane=metadata&chip=outside_view')).chip).toBe(
      'outside_view'
    );
    expect(readReviewUrl(new URLSearchParams('lane=dupes&chip=failed_files')).chip).toBeNull();
    expect(readReviewUrl(new URLSearchParams('chip=nope')).chip).toBeNull();
  });
});
