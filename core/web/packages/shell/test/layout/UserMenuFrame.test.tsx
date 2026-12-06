// file: core/web/packages/shell/test/layout/UserMenuFrame.test.tsx
// version: 0.1.0
// guid: 3c8f1e52-7a96-4d04-b2e8-a5d0c9f7b146
// last-edited: 2026-11-21

// UserMenuFrame reads the shell's auth shape and takes its two server calls as
// props, so this test drives it with a Gotham AuthState of its own and no
// audiobook module.

import { describe, it, expect, vi } from 'vitest';
import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { renderWithProviders } from './render';
import { UserMenuFrame, type UserMenuFrameProps } from '../../src/layout/UserMenuFrame';

const navigateSpy = vi.fn();
vi.mock('react-router', async () => {
  const actual = await vi.importActual<typeof import('react-router')>('react-router');
  return { ...actual, useNavigate: () => navigateSpy };
});

function props(over: Partial<UserMenuFrameProps['auth']> = {}): UserMenuFrameProps {
  return {
    auth: {
      status: 'authenticated',
      user: { id: 'u1', username: 'robin', email: 'dick@wayne.example' },
      logout: vi.fn().mockResolvedValue(undefined),
      refresh: vi.fn().mockResolvedValue(undefined),
      ...over,
    },
    onSaveProfile: vi.fn().mockResolvedValue(undefined),
    onChangePassword: vi.fn().mockResolvedValue(undefined),
  };
}

describe('UserMenuFrame', () => {
  it.each(['loading', 'anonymous', 'error'] as const)('renders nothing while status is %s', (status) => {
    const { container } = renderWithProviders(<UserMenuFrame {...props({ status })} />);
    expect(container).toBeEmptyDOMElement();
  });

  it('renders nothing when authenticated without a user (auth disabled)', () => {
    const { container } = renderWithProviders(<UserMenuFrame {...props({ user: null })} />);
    expect(container).toBeEmptyDOMElement();
  });

  it('shows the user, and a missing email as "No email set"', () => {
    renderWithProviders(<UserMenuFrame {...props({ user: { id: 'u1', username: 'robin' } })} />);
    expect(screen.getByText('RO')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: /robin/ }));
    expect(screen.getByText('No email set')).toBeInTheDocument();
  });

  it('hands the typed email to onSaveProfile, then refreshes auth, in that order', async () => {
    const p = props();
    const order: string[] = [];
    (p.onSaveProfile as ReturnType<typeof vi.fn>).mockImplementation(async () => void order.push('save'));
    (p.auth.refresh as ReturnType<typeof vi.fn>).mockImplementation(async () => void order.push('refresh'));
    renderWithProviders(<UserMenuFrame {...p} />);
    fireEvent.click(screen.getByRole('button', { name: /robin/ }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Edit profile' }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText('Email'), { target: { value: 'tim@wayne.example' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(p.onSaveProfile).toHaveBeenCalledExactlyOnceWith('tim@wayne.example');
    expect(order).toEqual(['save', 'refresh']);
  });

  it('hands both passwords to onChangePassword as positional arguments', async () => {
    const p = props();
    renderWithProviders(<UserMenuFrame {...p} />);
    fireEvent.click(screen.getByRole('button', { name: /robin/ }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Change password' }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText('Current password'), { target: { value: 'old-signal' } });
    fireEvent.change(within(dialog).getByLabelText('New password'), { target: { value: 'new-signal-1' } });
    fireEvent.change(within(dialog).getByLabelText('Confirm new password'), { target: { value: 'new-signal-1' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(p.onChangePassword).toHaveBeenCalledTimes(1));
    expect(p.onChangePassword).toHaveBeenCalledWith('old-signal', 'new-signal-1');
  });

  it('shows a rejected save and does not refresh', async () => {
    const p = props();
    (p.onSaveProfile as ReturnType<typeof vi.fn>).mockRejectedValue(new Error('Bat-mail bounced'));
    renderWithProviders(<UserMenuFrame {...p} />);
    fireEvent.click(screen.getByRole('button', { name: /robin/ }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Edit profile' }));
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Save' }));
    expect(await screen.findByText('Bat-mail bounced')).toBeInTheDocument();
    expect(p.auth.refresh).not.toHaveBeenCalled();
  });

  it('logs out through auth.logout and goes to /login', async () => {
    navigateSpy.mockReset();
    const p = props();
    renderWithProviders(<UserMenuFrame {...p} />);
    fireEvent.click(screen.getByRole('button', { name: /robin/ }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Logout' }));
    await waitFor(() => expect(navigateSpy).toHaveBeenCalledExactlyOnceWith('/login'));
    expect(p.auth.logout).toHaveBeenCalledTimes(1);
  });
});

describe('UserMenuFrame password values', () => {
  function openPassword(p: UserMenuFrameProps) {
    renderWithProviders(<UserMenuFrame {...p} />);
    fireEvent.click(screen.getByRole('button', { name: /robin/ }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Change password' }));
    const dialog = screen.getByRole('dialog');
    const fields = ['Current password', 'New password', 'Confirm new password'].map((l) => within(dialog).getByLabelText(l));
    fireEvent.change(fields[0], { target: { value: 'old-signal' } });
    fireEvent.change(fields[1], { target: { value: 'new-signal-1' } });
    fireEvent.change(fields[2], { target: { value: 'new-signal-1' } });
    return { dialog, fields };
  }

  // The fields are read through the elements held before the dialog closes: the
  // values they last rendered are the values the frame still held in state.
  it('drops all three when the dialog is cancelled', async () => {
    const { dialog, fields } = openPassword(props());
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    for (const f of fields) await waitFor(() => expect(f).toHaveValue(''));
  });

  it('drops all three after a successful change', async () => {
    const p = props();
    const { dialog, fields } = openPassword(p);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(p.onChangePassword).toHaveBeenCalledTimes(1));
    for (const f of fields) await waitFor(() => expect(f).toHaveValue(''));
  });

  it('keeps them after a refused change, so the user can correct one', async () => {
    const p = props();
    (p.onChangePassword as ReturnType<typeof vi.fn>).mockRejectedValue(new Error('the current password is wrong'));
    const { dialog, fields } = openPassword(p);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    expect(await within(dialog).findByText('the current password is wrong')).toBeInTheDocument();
    expect(fields.map((f) => (f as HTMLInputElement).value)).toEqual(['old-signal', 'new-signal-1', 'new-signal-1']);
  });
});

describe('UserMenuFrame password submit', () => {
  it('sends one change for two Enters while the first is in flight', async () => {
    const p = props();
    let finish: () => void = () => {};
    (p.onChangePassword as ReturnType<typeof vi.fn>).mockImplementation(() => new Promise<void>((r) => (finish = r)));
    renderWithProviders(<UserMenuFrame {...p} />);
    fireEvent.click(screen.getByRole('button', { name: /robin/ }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Change password' }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText('Current password'), { target: { value: 'old-signal' } });
    fireEvent.change(within(dialog).getByLabelText('New password'), { target: { value: 'new-signal-1' } });
    fireEvent.change(within(dialog).getByLabelText('Confirm new password'), { target: { value: 'new-signal-1' } });
    const confirm = within(dialog).getByLabelText('Confirm new password');
    fireEvent.keyDown(confirm, { key: 'Enter' });
    fireEvent.keyDown(confirm, { key: 'Enter' });
    expect(within(dialog).getByRole('button', { name: 'Saving…' })).toBeDisabled();
    fireEvent.keyDown(confirm, { key: 'Enter' });
    finish();
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(p.onChangePassword).toHaveBeenCalledTimes(1);
  });
});

describe('UserMenuFrame password minimum', () => {
  function submitShort(p: UserMenuFrameProps) {
    renderWithProviders(<UserMenuFrame {...p} />);
    fireEvent.click(screen.getByRole('button', { name: /robin/ }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Change password' }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText('Current password'), { target: { value: 'old-signal' } });
    fireEvent.change(within(dialog).getByLabelText('New password'), { target: { value: 'short' } });
    fireEvent.change(within(dialog).getByLabelText('Confirm new password'), { target: { value: 'short' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    return dialog;
  }

  // The minimum is core's (core.auth.password.min_length, operator-set): without
  // a host-given minimum the frame sends the password and shows core's refusal.
  it('leaves the minimum to the server when the host gives none', async () => {
    const p = props();
    (p.onChangePassword as ReturnType<typeof vi.fn>).mockRejectedValue(
      new Error('both passwords are required and the new one must meet the minimum length'),
    );
    const dialog = submitShort(p);
    await waitFor(() => expect(p.onChangePassword).toHaveBeenCalledExactlyOnceWith('old-signal', 'short'));
    expect(await within(dialog).findByText('both passwords are required and the new one must meet the minimum length')).toBeInTheDocument();
    expect(within(dialog).queryByText(/must be at least/)).not.toBeInTheDocument();
  });

  it('refuses a password under a host-given minimum before calling the host', async () => {
    const p = { ...props(), minPasswordLength: 8 };
    const dialog = submitShort(p);
    expect(await within(dialog).findByText('New password must be at least 8 characters')).toBeInTheDocument();
    expect(p.onChangePassword).not.toHaveBeenCalled();
  });
});

describe('UserMenuFrame profile submit', () => {
  it('sends one save for two Enters while the first is in flight', async () => {
    const p = props();
    let finish: () => void = () => {};
    (p.onSaveProfile as ReturnType<typeof vi.fn>).mockImplementation(() => new Promise<void>((r) => (finish = r)));
    renderWithProviders(<UserMenuFrame {...p} />);
    fireEvent.click(screen.getByRole('button', { name: /robin/ }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Edit profile' }));
    const dialog = screen.getByRole('dialog');
    const email = within(dialog).getByLabelText('Email');
    fireEvent.change(email, { target: { value: 'tim@wayne.example' } });
    fireEvent.keyDown(email, { key: 'Enter' });
    fireEvent.keyDown(email, { key: 'Enter' });
    expect(within(dialog).getByRole('button', { name: 'Saving…' })).toBeDisabled();
    fireEvent.keyDown(email, { key: 'Enter' });
    finish();
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(p.onSaveProfile).toHaveBeenCalledTimes(1);
  });
});
