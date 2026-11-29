// file: core/web/packages/shell/test/layout/UserMenu.test.tsx
// version: 0.1.0
// guid: 4a7d3c91-0e58-4b26-9f13-c8e2b6a5d704
// last-edited: 2026-11-22

// The shell's UserMenu with no host callbacks: the profile and password saves go
// to core's own routes (PATCH /me, PUT /me/password), with the bodies core.json
// declares, and a refusal reaches the dialog instead of being dropped. A host's
// own callbacks, when given, still win (ABO's pre-flip binding passes its own).

import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { createShellClient } from '../../src/api/client';
import { AuthProvider } from '../../src/auth';
import { AuthClientContext, AuthContext } from '../../src/auth/context';
import type { AuthState } from '../../src/contracts';
import { UserMenu } from '../../src/layout/UserMenu';
import { coreProblem } from '../fixtures/coreProblems';
import { renderWithProviders } from './render';

interface Seen {
  method: string;
  path: string;
  body: unknown;
}

function setup(answer: (seen: Seen) => Response) {
  const calls: Seen[] = [];
  const client = createShellClient({
    buildId: 'test',
    shell: true,
    baseUrl: 'http://192.0.2.1',
    fetch: async (input, init) => {
      const req = input instanceof Request ? input : new Request(input, init);
      const text = await req.clone().text();
      const seen = { method: req.method, path: new URL(req.url).pathname, body: text ? JSON.parse(text) : undefined };
      calls.push(seen);
      return answer(seen);
    },
  });
  const refresh = vi.fn().mockResolvedValue(undefined);
  const auth: AuthState = {
    status: 'authenticated',
    user: { id: 'u1', username: 'robin', email: 'dick@wayne.example' },
    permissions: [],
    method: 'session',
    ownerVerified: false,
    authDisabled: false,
    setupRequired: false,
    error: null,
    refresh,
    logout: vi.fn().mockResolvedValue(undefined),
  };
  return { calls, refresh, client, auth };
}

function mount(s: ReturnType<typeof setup>, props: Parameters<typeof UserMenu>[0] = {}) {
  return renderWithProviders(
    <AuthClientContext value={s.client}>
      <AuthContext value={s.auth}>
        <UserMenu {...props} />
      </AuthContext>
    </AuthClientContext>,
  );
}

function openProfile() {
  fireEvent.click(screen.getByRole('button', { name: /robin/ }));
  fireEvent.click(screen.getByRole('menuitem', { name: 'Edit profile' }));
  return screen.getByRole('dialog');
}

function openPassword() {
  fireEvent.click(screen.getByRole('button', { name: /robin/ }));
  fireEvent.click(screen.getByRole('menuitem', { name: 'Change password' }));
  return screen.getByRole('dialog');
}

describe('UserMenu default saves', () => {
  it('PATCHes /me with the email, then refreshes auth', async () => {
    const s = setup(() => Response.json({ id: 'u1', username: 'robin', email_verified: false, roles: [], status: 'active' }));
    mount(s);
    const dialog = openProfile();
    fireEvent.change(within(dialog).getByLabelText('Email'), { target: { value: 'tim@wayne.example' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(s.calls).toEqual([{ method: 'PATCH', path: '/api/core/v1/me', body: { email: 'tim@wayne.example' } }]);
    expect(s.refresh).toHaveBeenCalledTimes(1);
  });

  it('PUTs /me/password with current and new, the body core.json declares', async () => {
    const s = setup(() => new Response(null, { status: 204 }));
    mount(s);
    const dialog = openPassword();
    fireEvent.change(within(dialog).getByLabelText('Current password'), { target: { value: 'old-signal' } });
    fireEvent.change(within(dialog).getByLabelText('New password'), { target: { value: 'new-signal-1' } });
    fireEvent.change(within(dialog).getByLabelText('Confirm new password'), { target: { value: 'new-signal-1' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(s.calls).toEqual([
      { method: 'PUT', path: '/api/core/v1/me/password', body: { current: 'old-signal', new: 'new-signal-1' } },
    ]);
  });

  // core's validation refusals (httpapi.Invalid, core/internal/authhttp/me.go and
  // errors.go) carry no detail, title the status text and put the message in
  // errors[0]. The dialog must show that message alone: not the title, and not
  // an "ApiCallError: " prefix. The replies are core's own (fixtures/coreProblems.ts).

  function submitPassword(current: string, next: string) {
    const dialog = openPassword();
    fireEvent.change(within(dialog).getByLabelText('Current password'), { target: { value: current } });
    fireEvent.change(within(dialog).getByLabelText('New password'), { target: { value: next } });
    fireEvent.change(within(dialog).getByLabelText('Confirm new password'), { target: { value: next } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    return dialog;
  }

  it('shows core\'s refusal of a wrong current password, exactly, and keeps the dialog open', async () => {
    const s = setup(() => coreProblem('PUT /api/core/v1/me/password wrong-current'));
    mount(s);
    const dialog = submitPassword('wrong-signal', 'new-signal-1');
    const shown = await within(dialog).findByText('the current password is wrong');
    expect(shown.textContent).toBe('the current password is wrong');
    expect(screen.getByRole('dialog')).toBeInTheDocument();
  });

  it('shows core\'s refusal of a new password below its minimum, exactly', async () => {
    const s = setup(() => coreProblem('PUT /api/core/v1/me/password too-short'));
    mount(s);
    const dialog = submitPassword('old-signal', 'new-signal-1');
    const shown = await within(dialog).findByText('both passwords are required and the new one must meet the minimum length');
    expect(shown.textContent).toBe('both passwords are required and the new one must meet the minimum length');
  });

  it('shows core\'s refusal of an e-mail address that is not plain, exactly', async () => {
    const s = setup(() => coreProblem('PATCH /api/core/v1/me email-not-plain'));
    mount(s);
    const dialog = openProfile();
    fireEvent.change(within(dialog).getByLabelText('Email'), { target: { value: 'tim drake@wayne.example' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    const shown = await within(dialog).findByText('use a plain ASCII address: letters, digits and punctuation, no spaces');
    expect(shown.textContent).toBe('use a plain ASCII address: letters, digits and punctuation, no spaces');
    expect(s.refresh).not.toHaveBeenCalled();
  });

  it('uses a host callback instead of the route when one is given', async () => {
    const s = setup(() => new Response(null, { status: 500 }));
    const onSaveProfile = vi.fn().mockResolvedValue(undefined);
    mount(s, { onSaveProfile });
    const dialog = openProfile();
    fireEvent.change(within(dialog).getByLabelText('Email'), { target: { value: 'tim@wayne.example' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(onSaveProfile).toHaveBeenCalledExactlyOnceWith('tim@wayne.example'));
    expect(s.calls).toEqual([]);
  });
});

describe('UserMenu and an account with no password', () => {
  function meReply(hasPassword: boolean) {
    return (seen: Seen) => {
      if (seen.path === '/api/core/v1/auth/status') return Response.json({ has_users: true, auth_disabled: false, setup_required: false });
      if (seen.path === '/api/core/v1/me') {
        return Response.json({
          user: {
            id: 'u1', username: 'robin', email: 'dick@wayne.example', email_verified: true, has_password: hasPassword,
            password_reset_required: false, sign_in_restricted: false, roles: ['viewer'], status: 'active',
            created_at: '2026-11-10T21:00:00Z', updated_at: '2026-11-10T21:00:00Z',
          },
          permissions: ['core:self'],
          method: 'session',
          owner_verified: false,
        });
      }
      throw new Error(`unexpected ${seen.method} ${seen.path}`);
    };
  }

  // Through the real AuthProvider: /me's has_password reaches useAuth().user.
  function mountSignedIn(hasPassword: boolean, props: Parameters<typeof UserMenu>[0] = {}) {
    const s = setup(meReply(hasPassword));
    renderWithProviders(
      <AuthProvider client={s.client}>
        <UserMenu {...props} />
      </AuthProvider>,
    );
    return s;
  }

  async function openMenu() {
    fireEvent.click(await screen.findByRole('button', { name: /robin/ }));
    return screen.getByRole('menu');
  }

  it('offers no password change when /me says the account has no password', async () => {
    mountSignedIn(false);
    const menu = await openMenu();
    expect(within(menu).queryByRole('menuitem', { name: 'Change password' })).not.toBeInTheDocument();
    expect(within(menu).getByRole('menuitem', { name: 'Edit profile' })).toBeInTheDocument();
  });

  it('offers the password change when /me says the account has one', async () => {
    mountSignedIn(true);
    const menu = await openMenu();
    expect(within(menu).getByRole('menuitem', { name: 'Change password' })).toBeInTheDocument();
  });

  it('still offers a host callback for an account with no password', async () => {
    mountSignedIn(false, { onChangePassword: vi.fn().mockResolvedValue(undefined) });
    const menu = await openMenu();
    expect(within(menu).getByRole('menuitem', { name: 'Change password' })).toBeInTheDocument();
  });
});

describe('UserMenu host callbacks and network errors', () => {
  function fillPassword(dialog: HTMLElement) {
    fireEvent.change(within(dialog).getByLabelText('Current password'), { target: { value: 'old-signal' } });
    fireEvent.change(within(dialog).getByLabelText('New password'), { target: { value: 'new-signal-1' } });
    fireEvent.change(within(dialog).getByLabelText('Confirm new password'), { target: { value: 'new-signal-1' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
  }

  it("uses a host password callback instead of PUT /me/password", async () => {
    const s = setup(() => new Response(null, { status: 500 }));
    const onChangePassword = vi.fn().mockResolvedValue(undefined);
    mount(s, { onChangePassword });
    fillPassword(openPassword());
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(onChangePassword).toHaveBeenCalledExactlyOnceWith('old-signal', 'new-signal-1');
    expect(s.calls).toEqual([]);
  });

  // fetch rejects with a TypeError when the server cannot be reached; the dialog
  // shows its message alone, as it does a Problem's.
  it('shows a network failure of the profile save without a "TypeError:" prefix', async () => {
    const s = setup(() => {
      throw new TypeError('Failed to fetch');
    });
    mount(s);
    const dialog = openProfile();
    fireEvent.change(within(dialog).getByLabelText('Email'), { target: { value: 'tim@wayne.example' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    const shown = await within(dialog).findByText(/Failed to fetch/);
    expect(shown.textContent).toBe('Failed to fetch');
    expect(dialog.textContent).not.toMatch(/TypeError:|ApiCallError:/);
    expect(s.refresh).not.toHaveBeenCalled();
  });

  it('shows a network failure of the password save without a "TypeError:" prefix', async () => {
    const s = setup(() => {
      throw new TypeError('Failed to fetch');
    });
    mount(s);
    const dialog = openPassword();
    fillPassword(dialog);
    const shown = await within(dialog).findByText(/Failed to fetch/);
    expect(shown.textContent).toBe('Failed to fetch');
    expect(dialog.textContent).not.toMatch(/TypeError:|ApiCallError:/);
  });

  it('shows a refused save without an "ApiCallError:" prefix', async () => {
    const s = setup(() => coreProblem('PUT /api/core/v1/me/password wrong-current'));
    mount(s);
    const dialog = openPassword();
    fillPassword(dialog);
    await within(dialog).findByText('the current password is wrong');
    expect(dialog.textContent).not.toMatch(/TypeError:|ApiCallError:|Unprocessable Entity/);
  });
});
