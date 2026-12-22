// file: web/src/components/feedback/FeedbackButton.test.tsx
// guid: 201570af-d517-4697-a8c5-b59279a40e70

import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { useOptionalAuth } from '../../contexts/AuthContext';
import { sendFeedback } from '../../services/feedbackApi';
import { FeedbackButton } from './FeedbackButton';

vi.mock('../../services/feedbackApi');
vi.mock('../../contexts/AuthContext');
const toast = vi.fn();
vi.mock('../toast/ToastProvider', () => ({ useToast: () => ({ toast }) }));

const signIn = (id: string) => vi.mocked(useOptionalAuth).mockReturnValue({ user: { id } } as never);
const show = () =>
  render(
    <MemoryRouter initialEntries={['/books/library?search=dune']}>
      <FeedbackButton />
    </MemoryRouter>
  );
const open = () => fireEvent.click(screen.getByRole('button', { name: 'send feedback' }));
const box = () => screen.getByRole<HTMLTextAreaElement>('textbox', { name: 'Your message' });
const type = (value: string) => fireEvent.change(box(), { target: { value } });
const send = () => fireEvent.click(screen.getByRole('button', { name: 'Send' }));

describe('FeedbackButton', () => {
  beforeEach(() => {
    localStorage.clear();
    toast.mockReset();
    vi.mocked(sendFeedback).mockReset().mockResolvedValue();
    signIn('u1');
  });

  it('sends the message with its kind and page, then starts afresh', async () => {
    show();
    open();
    expect(screen.getByRole('button', { name: 'Send' })).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: 'Idea' }));
    type('A sleep timer');
    send();
    await waitFor(() => expect(toast).toHaveBeenCalledWith(expect.stringContaining('received'), 'success'));
    expect(sendFeedback).toHaveBeenCalledWith({
      client_id: expect.stringMatching(/^[0-9a-f]{32}$/),
      kind: 'idea',
      message: 'A sleep timer',
      page: '/books/library?search=dune',
    });
    expect(localStorage.getItem('feedback-draft:u1')).toBeNull();
  });

  it('keeps the text through a failed send and a reload, and retries as the same draft', async () => {
    vi.mocked(sendFeedback).mockRejectedValueOnce(new Error('HTTP 503'));
    const first = show();
    open();
    type('It broke');
    send();
    expect(await screen.findByRole('alert')).toHaveTextContent('HTTP 503');
    expect(box()).toHaveValue('It broke');

    first.unmount();
    show();
    open();
    expect(box()).toHaveValue('It broke');
    send();
    await waitFor(() => expect(sendFeedback).toHaveBeenCalledTimes(2));
    const [a, b] = vi.mocked(sendFeedback).mock.calls.map(([r]) => r.client_id);
    expect(b).toBe(a);
  });

  it("does not show one person's draft to another on the same browser", () => {
    const first = show();
    open();
    type('private');
    first.unmount();
    signIn('u2');
    show();
    open();
    expect(box()).toHaveValue('');
  });

  it('refuses a message over the limit without cutting it', () => {
    show();
    open();
    type('x'.repeat(5001));
    expect(screen.getByRole('button', { name: 'Send' })).toBeDisabled();
    expect(box().value).toHaveLength(5001);
  });
});
