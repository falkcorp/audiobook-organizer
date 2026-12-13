// file: web/src/components/system/ThrottlePanel.test.tsx
// guid: 0b6e9a52-84d1-4f3c-b7a9-2c5e18d6f340

import { render, screen, waitFor, fireEvent, within } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import { ThrottlePanel } from './ThrottlePanel';
import * as api from '../../services/api';
import * as perm from '../../hooks/useLibraryPermission';

vi.mock('../../services/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../services/api')>()),
  getProviderThrottles: vi.fn(),
  releaseProviderHold: vi.fn(),
}));

const holds: api.ProviderThrottle[] = [
  {
    provider_id: 'audible',
    reason: 'quota',
    detail: 'daily budget spent',
    until: '2026-10-30T20:00:00Z',
    seconds_remaining: 7260,
  },
  {
    provider_id: 'google-books',
    reason: 'rate_limit',
    until: '2026-10-30T19:00:00Z',
    seconds_remaining: 90,
  },
];

describe('ThrottlePanel', () => {
  beforeEach(() => {
    vi.restoreAllMocks();
    vi.mocked(api.getProviderThrottles).mockReset().mockResolvedValue(holds);
    vi.mocked(api.releaseProviderHold).mockReset().mockResolvedValue(undefined);
  });

  it('renders each hold with its reason, detail and time left', async () => {
    render(<ThrottlePanel />);
    const row = await screen.findByTestId('throttle-audible');
    expect(row).toHaveTextContent('quota');
    expect(row).toHaveTextContent('daily budget spent');
    expect(row).toHaveTextContent('2h 1m left');
    expect(screen.getByTestId('throttle-google-books')).toHaveTextContent('1m left');
  });

  it('shows an empty state and disables Reset all when nothing is held', async () => {
    vi.mocked(api.getProviderThrottles).mockResolvedValue([]);
    render(<ThrottlePanel />);
    expect(await screen.findByText('No providers are on hold.')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Reset all' })).toBeDisabled();
  });

  it("Reset now releases that provider's hold, then refetches", async () => {
    render(<ThrottlePanel />);
    const row = await screen.findByTestId('throttle-audible');
    fireEvent.click(row.querySelector('button') as HTMLButtonElement);
    await waitFor(() => expect(api.releaseProviderHold).toHaveBeenCalledWith('audible'));
    expect(api.releaseProviderHold).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(api.getProviderThrottles).toHaveBeenCalledTimes(2));
  });

  it('Reset all releases every listed hold', async () => {
    render(<ThrottlePanel />);
    await screen.findByTestId('throttle-audible');
    fireEvent.click(screen.getByRole('button', { name: 'Reset all' }));
    await waitFor(() => expect(api.releaseProviderHold).toHaveBeenCalledTimes(2));
    expect(vi.mocked(api.releaseProviderHold).mock.calls.map((c) => c[0])).toEqual([
      'audible',
      'google-books',
    ]);
  });

  it('disables every reset button while a release is in flight', async () => {
    let finish: () => void = () => {};
    vi.mocked(api.releaseProviderHold).mockReturnValue(
      new Promise<void>((resolve) => {
        finish = resolve;
      })
    );
    render(<ThrottlePanel />);
    const row = await screen.findByTestId('throttle-audible');
    fireEvent.click(row.querySelector('button') as HTMLButtonElement);
    await waitFor(() => expect(screen.getByRole('button', { name: 'Resetting…' })).toBeDisabled());
    expect(screen.getByRole('button', { name: 'Reset all' })).toBeDisabled();
    expect(within(screen.getByTestId('throttle-google-books')).getByRole('button')).toBeDisabled();
    finish();
    await waitFor(() => expect(screen.getByRole('button', { name: 'Reset all' })).toBeEnabled());
  });

  it('shows the error when a release is refused, and keeps going', async () => {
    vi.mocked(api.releaseProviderHold)
      .mockRejectedValueOnce(new Error('hold_changed'))
      .mockResolvedValueOnce(undefined);
    render(<ThrottlePanel />);
    await screen.findByTestId('throttle-audible');
    fireEvent.click(screen.getByRole('button', { name: 'Reset all' }));
    expect(await screen.findByText('audible: hold_changed')).toBeInTheDocument();
    expect(api.releaseProviderHold).toHaveBeenCalledTimes(2);
    expect(screen.getByRole('button', { name: 'Reset all' })).toBeEnabled();
  });

  it('shows the load error', async () => {
    vi.mocked(api.getProviderThrottles).mockRejectedValue(new Error('boom'));
    render(<ThrottlePanel />);
    expect(await screen.findByText('boom')).toBeInTheDocument();
  });

  it('disables reset buttons for a caller without settings.manage', async () => {
    vi.spyOn(perm, 'useHasPermission').mockReturnValue(false);
    render(<ThrottlePanel />);
    const row = await screen.findByTestId('throttle-audible');
    expect(row.querySelector('button')).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Reset all' })).toBeDisabled();
  });
});
