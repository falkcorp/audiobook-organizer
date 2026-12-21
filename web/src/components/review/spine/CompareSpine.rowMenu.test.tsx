// file: web/src/components/review/spine/CompareSpine.rowMenu.test.tsx
// guid: a29d6293-b1e9-46c2-9ba5-bd54bc152015
//
// The shared ⋮ menu on metadata rows routes through the lane's own handlers,
// so "No match" here is the lane's reject and search/retry are the row
// buttons' calls, not a second code path.

import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { CompareSpine, type SpineContext } from './CompareSpine';
import * as api from '../../../services/api';
import type { CandidateResult, Config } from '../../../services/api';
import type { MetadataAction } from '../reviewActions';
import type { RowState } from './rowState';

vi.mock('../../../services/api');

beforeEach(() => {
  vi.mocked(api.getConfig).mockResolvedValue({ root_dir: '' } as Config);
});

function noCandidateRow(id: string): CandidateResult {
  return {
    book: { id, title: `Book ${id}`, author: 'X', file_path: `/audio/${id}.m4a` },
    status: 'no_match',
  } as unknown as CandidateResult;
}

function setup(states = new Map<string, RowState>()) {
  const onAction = vi.fn<(a: MetadataAction) => void>();
  const onManualSearch = vi.fn();
  const onRetrySearch = vi.fn();
  const ctx: SpineContext = {
    rowState: (id) => states.get(id) ?? 'pending',
    isSelected: () => false,
    onToggleSelect: vi.fn(),
    onPreviewCover: vi.fn(),
    onAction,
    expandedId: null,
    onToggleExpand: vi.fn(),
    detailState: () => 'loaded',
    onManualSearch,
    onRetrySearch,
  };
  render(
    <MemoryRouter>
      <CompareSpine rows={[noCandidateRow('nm')]} viewMode="compact" ctx={ctx} />
    </MemoryRouter>
  );
  return { onAction, onManualSearch, onRetrySearch, user: userEvent.setup() };
}

describe('metadata row menu', () => {
  it('No match on a no-candidate row is the lane reject', async () => {
    const { onAction, user } = setup();
    await user.click(screen.getByRole('button', { name: 'Actions for Book nm' }));
    await user.click(screen.getByRole('menuitem', { name: /No match/ }));
    expect(onAction).toHaveBeenCalledWith({ lane: 'metadata', type: 'reject', id: 'nm' });
  });

  it('search and retry call the lane handlers', async () => {
    const { onManualSearch, onRetrySearch, user } = setup();
    await user.click(screen.getByRole('button', { name: 'Actions for Book nm' }));
    await user.click(screen.getByRole('menuitem', { name: /Search metadata/ }));
    expect(onManualSearch).toHaveBeenCalledWith('nm');
    await user.click(screen.getByRole('button', { name: 'Actions for Book nm' }));
    await user.click(screen.getByRole('menuitem', { name: /Retry automatic search/ }));
    expect(onRetrySearch).toHaveBeenCalledWith('nm');
  });

  it('opens the book page and leaves out No match once the row is decided', async () => {
    const { user } = setup(new Map([['nm', 'rejected' as RowState]]));
    await user.click(screen.getByRole('button', { name: 'Actions for Book nm' }));
    expect(screen.getByRole('menuitem', { name: /Open book/ })).toHaveAttribute('href', '/books/library/nm');
    expect(screen.queryByRole('menuitem', { name: /No match/ })).not.toBeInTheDocument();
  });
});
