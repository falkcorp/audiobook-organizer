// file: web/src/components/audiobooks/BookAudienceMenu.test.tsx
// guid: a78034f2-a2e4-4710-b6ca-0c04e6896bac

import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';

vi.mock('../../services/bookAudience', () => ({ setBookAudience: vi.fn() }));

import { setBookAudience } from '../../services/bookAudience';
import { BookAudienceMenu } from './BookAudienceMenu';

const mockSet = vi.mocked(setBookAudience);

describe('BookAudienceMenu', () => {
  beforeEach(() => {
    mockSet.mockReset();
    mockSet.mockResolvedValue({ updated: 2, not_found: [] });
  });

  it.each([
    ['Hide from others', { hidden_from_others: true }],
    ['Show to others', { hidden_from_others: false }],
    ['Mark explicit', { explicit: true }],
    ['Mark not explicit', { explicit: false }],
    ['Use Audible explicit flag', { reset_explicit: true }],
  ])('%s sends %o for every selected book', async (label, change) => {
    const onChanged = vi.fn();
    render(<BookAudienceMenu bookIds={['a', 'b']} onChanged={onChanged} />);
    await userEvent.click(screen.getByRole('button', { name: /visibility/i }));
    await userEvent.click(screen.getByText(label));
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(mockSet).toHaveBeenCalledWith(['a', 'b'], change);
  });

  it('is disabled with nothing selected', () => {
    render(<BookAudienceMenu bookIds={[]} />);
    expect(screen.getByRole('button', { name: /visibility/i })).toBeDisabled();
  });
});
