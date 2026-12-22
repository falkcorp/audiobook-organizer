// file: web/src/components/inbox/MetadataCard.test.tsx
// guid: bb9fce61-ba1f-4165-b4c4-a50d46f74120

import { fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { describe, expect, it, vi } from 'vitest';
import type { CandidateResult, OtherAuthor } from '../../services/api';
import { MetadataCard } from './MetadataCard';

function show(others: OtherAuthor[], book: Partial<CandidateResult['book']> = {}) {
  const onApply = vi.fn();
  const row = {
    status: 'matched',
    candidate_hash: 'h',
    book: { id: '1', title: 'Earthborn', author: others[0].name, file_path: '/x', other_authors: others, ...book },
    candidate: { title: 'Earthborn', author: 'Orson Scott Card', source: 'audible', score: 0.9 },
  } as unknown as CandidateResult;
  render(
    <MemoryRouter>
      <MetadataCard row={row} busy={false} onApply={onApply} onSkip={vi.fn()} onNoMatch={vi.fn()} />
    </MemoryRouter>
  );
  return () => {
    fireEvent.click(screen.getByRole('button', { name: 'Apply' }));
    return onApply.mock.lastCall?.[0];
  };
}

describe('MetadataCard replace author', () => {
  it('keeps the current author until the reviewer ticks them', () => {
    const apply = show([{ id: 7, name: 'Peter Purves' }]);
    expect(apply()).toEqual([]);
    fireEvent.click(screen.getByRole('checkbox', { name: 'Replace author Peter Purves with Orson Scott Card' }));
    expect(apply()).toEqual([7]);
    expect(screen.getByTestId('match-why')).toHaveTextContent('replaces the author Peter Purves with Orson Scott Card');
  });

  it('points out a likely narrator without ticking the box', () => {
    const apply = show([{ id: 7, name: 'Stefan Rudnicki', narrator: true }]);
    expect(apply()).toEqual([]);
    fireEvent.click(screen.getByRole('checkbox', { name: /usually a narrator/ }));
    expect(apply()).toEqual([7]);
  });

  it('offers no choice for an author the apply drops by itself', () => {
    show([{ id: 7, name: 'Stefan Rudnicki', drops: 'narrator' }]);
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument();
  });
});

describe('MetadataCard missing files', () => {
  it('says so when none of the files are on disk', () => {
    show([{ id: 7, name: 'Peter Purves' }], { all_files_missing: true });
    expect(screen.getByText('files missing')).toBeInTheDocument();
    expect(screen.getByText(/None of this book's files are on disk/)).toBeInTheDocument();
  });
});
