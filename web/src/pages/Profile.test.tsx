// file: web/src/pages/Profile.test.tsx
// guid: 5b0e6d3c-7f18-4e2a-9c64-d1a2f8b3e907

import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import Profile from './Profile';
import * as identity from '../services/coreIdentity';
import * as history from '../services/readingHistory';
import type { ReadingStats } from '../services/readingHistory';

const auth = vi.hoisted(() => ({ authEnabled: true, refresh: vi.fn() }));

vi.mock('../contexts/AuthContext', () => ({
  useAuth: () => ({
    user: auth.authEnabled
      ? { id: 'u1', username: 'bruce', email: 'bruce@wayne.test', roles: ['viewer'] }
      : null,
    authEnabled: auth.authEnabled,
    initialized: true,
  }),
}));
vi.mock('@mediacore/shell', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@mediacore/shell')>()),
  useAuth: () => ({ refresh: auth.refresh }),
}));
vi.mock('../components/settings/APIKeysTab', () => ({ APIKeysTab: () => <p>keys go here</p> }));
vi.mock('../components/profile/AIAccessSection', () => ({
  AIAccessSection: () => <p>AI switches go here</p>,
}));
vi.mock('../services/coreIdentity', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../services/coreIdentity')>()),
  getMyAccount: vi.fn(),
  listMySessions: vi.fn(),
  revokeMySession: vi.fn(),
  listMySignIns: vi.fn(),
  updateMe: vi.fn(),
  changePassword: vi.fn(),
}));
vi.mock('../services/readingHistory', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../services/readingHistory')>()),
  getReadingStats: vi.fn(),
}));

const api = vi.mocked(identity);
const account: identity.MyAccount = {
  id: 'u1',
  username: 'bruce',
  email: 'bruce@wayne.test',
  roles: ['viewer'],
  created_at: '2026-01-01T00:00:00Z',
  has_password: true,
  method: 'session',
};
const session = (public_id: string, current: boolean, user_agent: string): identity.MySession => ({
  public_id,
  current,
  user_agent,
  origin: 'login',
  created_at: '2026-12-01T00:00:00Z',
  last_seen: '2026-12-02T00:00:00Z',
  expires_at: '2027-01-01T00:00:00Z',
});
const stats: ReadingStats = {
  finished: 12,
  in_progress: 3,
  abandoned: 1,
  finished_elsewhere: 0,
  heard_seconds: 360000,
  unknown_length: 0,
  by_month: [
    { name: '2026-11', count: 2 },
    { name: '2026-12', count: 1 },
  ],
  by_year: [{ name: '2026', count: 3 }],
  undated: 9,
  top_authors: [{ name: 'Ann Author', count: 4 }],
  top_narrators: [],
  top_series: [],
  recent: [{ book_id: 'b1', title: 'A Book', status: 'in_progress', progress_pct: 40 }],
  missing_books: 0,
  unreadable: 0,
};
const MAC_CHROME = 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/140.0 Safari/537.36';
const IPHONE = 'Mozilla/5.0 (iPhone; CPU iPhone OS 19_0) Version/19.0 Safari/604.1';
const WINDOWS_FIREFOX = 'Mozilla/5.0 (Windows NT 10.0) Firefox/145.0';

const show = () =>
  render(
    <MemoryRouter>
      <Profile />
    </MemoryRouter>
  );

beforeEach(() => {
  vi.clearAllMocks();
  auth.authEnabled = true;
  api.getMyAccount.mockResolvedValue(account);
  api.listMySessions.mockResolvedValue([
    session('s1', true, MAC_CHROME),
    session('s2', false, IPHONE),
    session('s3', false, WINDOWS_FIREFOX),
  ]);
  api.revokeMySession.mockResolvedValue();
  api.listMySignIns.mockResolvedValue({
    signIns: [
      {
        provider: 'cfaccess',
        subject: 'abc…',
        email: 'bruce@wayne.test',
        linked_at: '2026-02-01T00:00:00Z',
      },
    ],
    unreadable: 0,
  });
  vi.mocked(history.getReadingStats).mockResolvedValue(stats);
});

describe('Profile', () => {
  it('shows the statistics, what they leave out, and the bars to a screen reader', async () => {
    show();
    const listening = await screen.findByRole('region', { name: 'Listening' });
    expect(await within(listening).findByText('12')).toBeInTheDocument();
    expect(within(listening).getByText('100')).toBeInTheDocument();
    expect(within(listening).getByLabelText('November 2026: 2 books')).toBeInTheDocument();
    expect(within(listening).getByText(/9 finished books have no finish date/)).toBeInTheDocument();
    expect(within(listening).getByRole('link', { name: 'A Book' })).toHaveAttribute(
      'href',
      '/books/library/b1'
    );
  });

  it('offers the history of every started book as CSV and JSON', async () => {
    show();
    await userEvent.click(screen.getByRole('button', { name: 'Download history' }));
    const href =
      screen.getByRole('menuitem', { name: 'All started books (JSON)' }).getAttribute('href') ?? '';
    expect(href).toMatch(/^\/api\/v1\/me\/reading-history\?/);
    expect(new URLSearchParams(href.split('?')[1]).get('status')).toBe(
      'finished,in_progress,abandoned'
    );
  });

  it('signs one session out, or every other one, never this browser', async () => {
    show();
    await userEvent.click(await screen.findByRole('button', { name: 'Sign out Safari on iPhone' }));
    expect(api.revokeMySession.mock.calls).toEqual([['s2']]);
    expect(screen.queryByRole('button', { name: 'Sign out Chrome on Mac' })).toBeNull();
    api.revokeMySession.mockClear();
    await waitFor(() =>
      expect(screen.getByRole('button', { name: 'Sign out all others' })).toBeEnabled()
    );
    await userEvent.click(screen.getByRole('button', { name: 'Sign out all others' }));
    expect(api.revokeMySession.mock.calls).toEqual([['s2'], ['s3']]);
  });

  it('saves a new email and refreshes the account the app holds', async () => {
    show();
    const email = await screen.findByLabelText('Email');
    await userEvent.clear(email);
    await userEvent.type(email, 'bat@wayne.test');
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(api.updateMe).toHaveBeenCalledWith({ email: 'bat@wayne.test' });
    await waitFor(() => expect(auth.refresh).toHaveBeenCalled());
  });

  it('refuses a mistyped new password without calling the server', async () => {
    show();
    await userEvent.type(await screen.findByLabelText('Current password'), 'old');
    await userEvent.type(screen.getByLabelText('New password'), 'new-one');
    await userEvent.type(screen.getByLabelText('New password again'), 'new-two');
    await userEvent.click(screen.getByRole('button', { name: 'Change password' }));
    expect(await screen.findByText('The new passwords do not match.')).toBeInTheDocument();
    expect(api.changePassword).not.toHaveBeenCalled();
  });

  it('has no password form for an account without one, and explains Cloudflare sessions', async () => {
    api.getMyAccount.mockResolvedValue({ ...account, has_password: false, method: 'ext:cfaccess' });
    api.listMySessions.mockResolvedValue([]);
    show();
    expect(await screen.findByText(/No password on this account/)).toBeInTheDocument();
    expect(screen.queryByLabelText('Current password')).toBeNull();
    expect(
      await screen.findByText(/Cloudflare Access, which keeps its own sessions/)
    ).toBeInTheDocument();
    expect(await screen.findByText(/Cloudflare Access · bruce@wayne.test/)).toBeInTheDocument();
  });

  it('can ask again after a failed load', async () => {
    api.getMyAccount.mockRejectedValueOnce(new Error('Too many requests'));
    show();
    expect(await screen.findByText('Too many requests')).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByLabelText('Current password')).toBeInTheDocument();
    expect(screen.queryByText('Too many requests')).toBeNull();
  });

  it('asks nothing about the account when sign-in is off', async () => {
    auth.authEnabled = false;
    show();
    expect(await screen.findByText('12')).toBeInTheDocument();
    expect(api.getMyAccount).not.toHaveBeenCalled();
    expect(screen.queryByText('keys go here')).toBeNull();
  });
});
