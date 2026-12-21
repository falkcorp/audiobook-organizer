// file: web/src/components/review/spine/RegroupSpine.collapse.test.tsx
// guid: aa49e2da-000c-406d-a7e5-ad1a4f6b9cdb
//
// Each kind group on the Review page folds away as one unit, so a 714-hold
// "Ambiguous folders" group can be collapsed to reach the groups below it.

import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { ThemeProvider } from '@mui/material/styles';
import { RegroupSpine } from './RegroupSpine';
import * as reviewPayload from '../../../lib/reviewPayload';
import {
  REGROUP_INITIAL_FILTERS,
  type RegroupBucket,
  type RegroupLane,
} from '../lanes/useRegroupLane';
import { appTheme } from '../../../theme';
import type { ReviewItem } from '../../../services/api';

vi.mock('../../../services/api', async () => {
  const actual =
    await vi.importActual<typeof import('../../../services/api')>('../../../services/api');
  return { ...actual, getConfig: vi.fn(async () => ({})), getBook: vi.fn(async () => undefined) };
});

function item(id: string, kind: string): ReviewItem {
  return {
    id,
    kind,
    dedup_key: id,
    folder_ref: `/audiobooks/${id}`,
    status: 'pending',
    summary: `Hold ${id}`,
    payload: JSON.stringify({ recommendedAction: 'combine', folder: `/audiobooks/${id}` }),
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  } as ReviewItem;
}

function bucket(kind: string, label: string, items: ReviewItem[]): RegroupBucket {
  return {
    kind,
    label,
    items,
    loadedForKind: items.length,
    totalForKind: items.length,
    truncated: false,
    hiddenBySearch: 0,
  };
}

const AMBIG = 'regroup.ambiguous';
const MULTI = 'regroup.multidisc';
const ITEMS = [item('a1', AMBIG), item('a2', AMBIG), item('m1', MULTI)];
const PAYLOADS = new Map(ITEMS.map((it) => [it.id, reviewPayload.parsePayload(it.payload)]));
const noop = () => {};

function makeLane(skipsByKind: RegroupLane['skipsByKind'] = {}): RegroupLane {
  return {
    loading: false,
    error: null,
    skipItem: noop,
    unskipAll: noop,
    skippedCount: 0,
    total: 3,
    queueTotal: 3,
    applyingTotal: 0,
    needsAttentionTotal: 0,
    loaded: 3,
    visible: 3,
    oldestSortIsPartial: false,
    filters: REGROUP_INITIAL_FILTERS,
    setFilters: noop,
    clearFilters: noop,
    filtersActive: false,
    kindOptions: [],
    isKindBusy: () => false,
    bulkAction: noop,
    skipsByKind,
    failedByKind: {},
    unrecordedByKind: {},
    notesByKind: {},
    dismissSkips: noop,
    refresh: noop,
    buckets: [
      bucket(AMBIG, 'Ambiguous folders', ITEMS.slice(0, 2)),
      bucket(MULTI, 'Multi-disc groups', ITEMS.slice(2)),
    ],
    approveItem: noop,
    rejectItem: noop,
    setAction: noop,
    isItemBusy: () => false,
    actionFor: () => 'combine',
    payloadFor: (it: ReviewItem) => PAYLOADS.get(it.id)!,
  } as RegroupLane;
}

function renderSpine(lane: RegroupLane) {
  return render(
    <MemoryRouter>
      <ThemeProvider theme={appTheme}>
        <RegroupSpine lane={lane} />
      </ThemeProvider>
    </MemoryRouter>
  );
}

beforeEach(() => {
  window.localStorage.clear();
});

describe('RegroupSpine group folding', () => {
  it('folds one group away and leaves the others, and its bulk buttons, in place', async () => {
    const user = userEvent.setup();
    renderSpine(makeLane());
    expect(screen.getByTestId('regroup-row-a1')).toBeInTheDocument();

    await user.click(screen.getByTestId(`regroup-toggle-${AMBIG}`));

    expect(screen.queryByTestId('regroup-row-a1')).not.toBeInTheDocument();
    expect(screen.queryByTestId('regroup-row-a2')).not.toBeInTheDocument();
    expect(screen.getByTestId('regroup-row-m1')).toBeInTheDocument();
    expect(screen.getByTestId(`regroup-approve-all-${AMBIG}`)).toBeInTheDocument();
    expect(screen.getByTestId(`regroup-toggle-${AMBIG}`)).toHaveAttribute('aria-expanded', 'false');

    await user.click(screen.getByText('Ambiguous folders'));
    expect(screen.getByTestId('regroup-row-a1')).toBeInTheDocument();
  });

  it('remembers a folded group across a reload', async () => {
    const user = userEvent.setup();
    const { unmount } = renderSpine(makeLane());
    await user.click(screen.getByTestId(`regroup-toggle-${AMBIG}`));
    unmount();

    renderSpine(makeLane());
    expect(screen.queryByTestId('regroup-row-a1')).not.toBeInTheDocument();
    expect(screen.getByTestId('regroup-row-m1')).toBeInTheDocument();
  });

  it('unfolds the group when a bulk report asks to reveal one of its rows', async () => {
    window.localStorage.setItem('review.regroup.collapsedKinds', JSON.stringify([AMBIG]));
    const user = userEvent.setup();
    renderSpine(
      makeLane({
        [AMBIG]: [
          { id: 'a2', action: 'combine', reason: 'undecided', code: 'REVIEW_ACTION_NOT_DECIDABLE' },
        ],
      })
    );
    expect(screen.queryByTestId('regroup-row-a2')).not.toBeInTheDocument();

    await user.click(screen.getByTestId('regroup-report-open-a2'));

    await waitFor(() => expect(screen.getByTestId('regroup-row-a2')).toBeInTheDocument());
  });
});
