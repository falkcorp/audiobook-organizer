// file: web/src/components/feedback/FeedbackWaitingBanner.test.tsx
// guid: b1030d62-0bbe-480d-8067-063182c07cee

import { act, render, screen } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { useHasPermission } from '../../hooks/useLibraryPermission';
import { getFeedbackStatus } from '../../services/feedbackApi';
import { FeedbackWaitingBanner } from './FeedbackWaitingBanner';

vi.mock('../../services/feedbackApi');
vi.mock('../../hooks/useLibraryPermission');

const minutesAgo = (n: number) => new Date(Date.now() - n * 60_000).toISOString();
const show = () => act(async () => void render(<FeedbackWaitingBanner />));

describe('FeedbackWaitingBanner', () => {
  beforeEach(() => {
    vi.mocked(useHasPermission).mockReset().mockReturnValue(true);
    vi.mocked(getFeedbackStatus).mockReset();
  });

  it('tells the owner what is stuck and why', async () => {
    vi.mocked(getFeedbackStatus).mockResolvedValue({ waiting: 2, oldest_waiting: minutesAgo(60), last_error: 'GitHub answered 401' });
    await show();
    expect(screen.getByRole('alert')).toHaveTextContent('2 feedback reports are waiting');
    expect(screen.getByRole('alert')).toHaveTextContent('GitHub answered 401');
  });

  it('is quiet while a new report is on its way', async () => {
    vi.mocked(getFeedbackStatus).mockResolvedValue({ waiting: 1, oldest_waiting: minutesAgo(1) });
    await show();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('does not ask for anyone but the owner', async () => {
    vi.mocked(useHasPermission).mockReturnValue(false);
    await show();
    expect(getFeedbackStatus).not.toHaveBeenCalled();
  });
});
