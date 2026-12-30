// file: core/web/packages/shell/test/auth.flow.test.tsx
// guid: b27a342c-3ad8-4850-9fe7-3a8be30da7e6

import { createTheme, ThemeProvider } from '@mui/material/styles';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { type ReactNode } from 'react';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { coreOperations } from '@mediacore/api-client';
import { createShellClient, type ShellClient } from '../src/api/client';
import { ShellContext } from '../src/app/context';
import {
  AuthProvider,
  InvitePage,
  LoginPage,
  ModulesHintsContext,
  RequireAuth,
  SetupPage,
  TempLoginPage,
  safeReturn,
  useAction,
  useAuth,
  useAuthClient,
  usePermission,
} from '../src/auth';
import type { InviteAcceptedProps, ModuleUI, Permission } from '../src/types';
import { coreProblem } from './fixtures/coreProblems';

// ---- a fake server ----------------------------------------------------------

const API = '/api/core/v1';

interface Call {
  method: string;
  path: string;
  url: string;
  body: unknown;
}

type Handler = (call: Call, req: Request) => Response | Promise<Response>;

function json(status: number, body?: unknown): Response {
  if (status === 204) return new Response(null, { status });
  return new Response(JSON.stringify(body ?? {}), { status, headers: { 'Content-Type': 'application/json' } });
}

const STATUS_OK = { has_users: true, auth_disabled: false, setup_required: false };
// Every error reply below is core's own, recorded by core/internal/authhttp
// (fixtures/coreProblems.ts): a test never writes an identity refusal by hand.
const NOT_SIGNED_IN = () => coreProblem('GET /api/core/v1/me no-session');

function me(permissions: string[] = []) {
  return json(200, {
    user: { id: 'u-1', username: 'bruce', roles: ['admin'], status: 'active' },
    permissions,
    method: 'session',
    owner_verified: false,
  });
}

/** `routes` maps "METHOD /path" (without the API prefix) to a handler; an unlisted request fails the test. */
function fakeServer(routes: Record<string, Handler>) {
  const calls: Call[] = [];
  const fetchFn: typeof fetch = async (input, init) => {
    const req = input instanceof Request ? input : new Request(input, init);
    const url = new URL(req.url);
    const text = await req.clone().text();
    const call: Call = { method: req.method, path: url.pathname, url: req.url, body: text ? JSON.parse(text) : undefined };
    calls.push(call);
    const handler = routes[`${req.method} ${url.pathname.replace(API, '')}`];
    if (!handler) throw new Error(`unexpected request ${req.method} ${url.pathname}`);
    return handler(call, req);
  };
  return { fetch: fetchFn, calls, count: (key: string) => calls.filter((c) => `${c.method} ${c.path.replace(API, '')}` === key).length };
}

function Probe() {
  const client = useAuthClient();
  return (
    <button
      onClick={() => {
        void client.GET('/api/core/v1/settings');
      }}
    >
      Reload settings
    </button>
  );
}

function renderApp(
  initial: string,
  routes: Record<string, Handler>,
  opts: { onSignedOut?: () => void; library?: ReactNode; registry?: readonly ModuleUI[] } = {},
) {
  const server = fakeServer(routes);
  const client: ShellClient = createShellClient({ buildId: 'test', shell: true, fetch: server.fetch });
  const router = createMemoryRouter(
    [
      { path: '/login', element: <LoginPage /> },
      { path: '/login/temp', element: <TempLoginPage /> },
      { path: '/setup', element: <SetupPage /> },
      { path: '/invite', element: <InvitePage /> },
      { path: '/books', element: <RequireAuth>{opts.library ?? <div>Library</div>}</RequireAuth> },
      { path: '/', element: <RequireAuth><div>Home</div></RequireAuth> },
    ],
    { initialEntries: [initial] },
  );
  const app = (
    <AuthProvider client={client} onSignedOut={opts.onSignedOut}>
      <RouterProvider router={router} />
    </AuthProvider>
  );
  const view = render(
    <ThemeProvider theme={createTheme()}>
      {opts.registry ? (
        <ShellContext.Provider value={{ appId: 'batcave', displayName: 'Batcave', client, registry: opts.registry }}>{app}</ShellContext.Provider>
      ) : (
        app
      )}
    </ThemeProvider>,
  );
  return { ...view, server, router, client };
}

beforeEach(() => {
  window.history.replaceState(null, '', '/');
});
afterEach(() => {
  vi.restoreAllMocks();
});

// ---- tests ------------------------------------------------------------------

describe('anonymous visitor and login', () => {
  it('goes to /login with the page they wanted, posts the login body and lands on the return path', async () => {
    let signedIn = false;
    const onSignedOut = vi.fn();
    const { server, router } = renderApp(
      '/books',
      {
        'GET /auth/status': () => json(200, STATUS_OK),
        'GET /me': () => (signedIn ? me() : NOT_SIGNED_IN()),
        'POST /auth/login': () => {
          signedIn = true;
          return json(200, { public_id: 'sess-1', expires_at: '2030-01-01T00:00:00Z' });
        },
      },
      { onSignedOut },
    );

    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeInTheDocument();
    expect(router.state.location.pathname).toBe('/login');
    expect(router.state.location.search).toBe('?return=%2Fbooks');

    const user = userEvent.setup();
    await user.type(screen.getByLabelText(/username/i), 'bruce');
    await user.type(screen.getByLabelText(/^password/i), 'wayne-manor-1939');
    await user.click(screen.getByRole('button', { name: 'Sign in' }));

    expect(await screen.findByText('Library')).toBeInTheDocument();
    expect(router.state.location.pathname).toBe('/books');
    expect(server.calls.find((c) => c.method === 'POST')?.body).toEqual({ username: 'bruce', password: 'wayne-manor-1939', remember: false });
    expect(server.count('GET /auth/status')).toBe(2); // the mount probe, then one refresh after login
    // The anonymous probe's own 401 is not a sign-out.
    expect(onSignedOut).not.toHaveBeenCalled();
  });

  it.each([
    ['POST /api/core/v1/auth/login wrong-password', 'the username or password is wrong'],
    ['POST /api/core/v1/auth/login reset-required', 'this account must reset its password with a reset link'],
    ['POST /api/core/v1/auth/login inactive-user', 'this account is not active'],
  ] as const)('shows %s in place, without leaving /login', async (key, text) => {
    const onSignedOut = vi.fn();
    const { router } = renderApp(
      '/login',
      {
        'GET /auth/status': () => json(200, STATUS_OK),
        'GET /me': NOT_SIGNED_IN,
        'POST /auth/login': () => coreProblem(key),
      },
      { onSignedOut },
    );
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText(/username/i), 'bruce');
    await user.type(screen.getByLabelText(/^password/i), 'not-it');
    await user.click(screen.getByRole('button', { name: 'Sign in' }));

    expect(await screen.findByText(text)).toBeInTheDocument();
    expect(router.state.location.pathname).toBe('/login');
    expect(onSignedOut).not.toHaveBeenCalled();
  });

  it.each(['//192.0.2.1', 'https://192.0.2.1/path', '/\\192.0.2.1'])('lands on / after login when the return is %s', async (unsafe) => {
    let signedIn = false;
    const { router } = renderApp(`/login?return=${encodeURIComponent(unsafe)}`, {
      'GET /auth/status': () => json(200, STATUS_OK),
      'GET /me': () => (signedIn ? me() : NOT_SIGNED_IN()),
      'POST /auth/login': () => {
        signedIn = true;
        return json(200, { public_id: 'sess-1', expires_at: '2030-01-01T00:00:00Z' });
      },
    });
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText(/username/i), 'bruce');
    await user.type(screen.getByLabelText(/^password/i), 'wayne-manor-1939');
    await user.click(screen.getByRole('button', { name: 'Sign in' }));

    expect(await screen.findByText('Home')).toBeInTheDocument();
    expect(router.state.location.pathname).toBe('/');
  });
});

describe('safeReturn', () => {
  it.each([
    [null, '/'],
    ['', '/'],
    ['books', '/'],
    ['//192.0.2.1', '/'],
    ['https://192.0.2.1/x', '/'],
    ['/\\192.0.2.1', '/'],
    ['//192.0.2.1/evil', '/'],
    ['/\\192.0.2.1/evil', '/'],
    ['/books\n/x', '/'],
    // Dot segments normalize to a pathname starting with "//" (scheme-relative on navigation).
    ['/.//192.0.2.1', '/'],
    ['/..//192.0.2.1', '/'],
    ['/%2e//192.0.2.1', '/'],
    ['/%2E%2E//192.0.2.1/evil', '/'],
    ['/a/..//192.0.2.1', '/'],
    ['/%5c192.0.2.1', '/'],
    ['/%5C192.0.2.1', '/'],
    ['/\t/192.0.2.1', '/'],
    ['/books\t', '/'],
    ['/books\r\n', '/'],
    ['/./books', '/books'],
    // Not a path at all, or a backslash first.
    ['\\/192.0.2.1', '/'],
    ['javascript:alert(1)', '/'],
    ['%2F%2F192.0.2.1', '/'],
    // Encoded forms are decoded once and checked again: an encoded slash, dot or control character is refused.
    ['/%2F/192.0.2.1', '/'],
    ['/%252e%252e//192.0.2.1', '/'],
    ['/%09/192.0.2.1', '/'],
    // Dot segments that stay inside the origin, with query and fragment kept.
    ['/a/./b/../c?x=1#y', '/a/c?x=1#y'],
    ['/../books', '/books'],
    ['/books', '/books'],
    ['/books/42?tab=files#top', '/books/42?tab=files#top'],
  ])('%j -> %j', (raw, want) => {
    expect(safeReturn(raw)).toBe(want);
  });
});

describe('setup', () => {
  it('routes to /setup while no user exists, without asking /me', async () => {
    const { router, server } = renderApp('/books', {
      'GET /auth/status': () => json(200, { has_users: false, auth_disabled: false, setup_required: true }),
    });
    expect(await screen.findByRole('heading', { name: 'Set up' })).toBeInTheDocument();
    expect(router.state.location.pathname).toBe('/setup');
    expect(server.count('GET /me')).toBe(0);
  });

  it('sends the bootstrap token with the account, then signs in', async () => {
    let setupDone = false;
    let signedIn = false;
    const { server, router } = renderApp('/setup', {
      'GET /auth/status': () =>
        json(200, setupDone ? STATUS_OK : { has_users: false, auth_disabled: false, setup_required: true }),
      'GET /me': () => (signedIn ? me() : NOT_SIGNED_IN()),
      'POST /auth/setup': () => {
        setupDone = true;
        return json(200, { id: 'u-1', username: 'bruce' });
      },
      'POST /auth/login': () => {
        signedIn = true;
        return json(200, { public_id: 'sess-1', expires_at: '2030-01-01T00:00:00Z' });
      },
    });
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText(/bootstrap token/i), 'tok-batcave');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await user.type(screen.getByLabelText(/username/i), 'bruce');
    await user.type(screen.getByLabelText(/^password/i), 'wayne-manor-1939');
    await user.type(screen.getByLabelText(/confirm password/i), 'wayne-manor-1939');
    await user.click(screen.getByRole('button', { name: 'Create account' }));

    expect(await screen.findByText('Home')).toBeInTheDocument();
    expect(router.state.location.pathname).toBe('/');
    const posts = server.calls.filter((c) => c.method === 'POST');
    expect(posts[0].path).toBe(`${API}/auth/setup`);
    expect(posts[0].body).toEqual({ username: 'bruce', password: 'wayne-manor-1939', bootstrap_token: 'tok-batcave' });
    expect(posts[1].body).toEqual({ username: 'bruce', password: 'wayne-manor-1939' });
  });

  it('returns to the token step when the server refuses the bootstrap token, and shows why', async () => {
    renderApp('/setup', {
      'GET /auth/status': () => json(200, { has_users: false, auth_disabled: false, setup_required: true }),
      'POST /auth/setup': () => coreProblem('POST /api/core/v1/auth/setup bootstrap-invalid'),
    });
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText(/bootstrap token/i), 'tok-wrong');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await user.type(screen.getByLabelText(/username/i), 'bruce');
    await user.type(screen.getByLabelText(/^password/i), 'wayne-manor-1939');
    await user.type(screen.getByLabelText(/confirm password/i), 'wayne-manor-1939');
    await user.click(screen.getByRole('button', { name: 'Create account' }));

    expect(await screen.findByText('the bootstrap token is wrong, expired or spent')).toBeInTheDocument();
    expect(screen.getByLabelText(/bootstrap token/i)).toBeInTheDocument();
  });

  // core checks the password before the token, and names the length to meet.
  it('says how long the password must be when core finds it too short', async () => {
    renderApp('/setup', {
      'GET /auth/status': () => json(200, { has_users: false, auth_disabled: false, setup_required: true }),
      'POST /auth/setup': () => coreProblem('POST /api/core/v1/auth/setup too-short'),
    });
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText(/bootstrap token/i), 'tok-batcave');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await user.type(screen.getByLabelText(/username/i), 'bruce');
    await user.type(screen.getByLabelText(/^password/i), 'short');
    await user.type(screen.getByLabelText(/confirm password/i), 'short');
    await user.click(screen.getByRole('button', { name: 'Create account' }));

    expect(await screen.findByText('the password must be at least 8 characters')).toBeInTheDocument();
  });
});

describe('a module that shows something once an invite is accepted', () => {
  function OneTimeKey({ username, holdContinue }: InviteAcceptedProps) {
    return (
      <div>
        <p>{`key for ${username}`}</p>
        <button type="button" onClick={() => holdContinue(true)}>hold</button>
        <button type="button" onClick={() => holdContinue(false)}>release</button>
      </div>
    );
  }
  const registry = [{ id: 'books', inviteAccepted: OneTimeKey } as unknown as ModuleUI];

  it('keeps the visitor on the page with the module content until Continue, which the module can hold', async () => {
    window.history.replaceState(null, '', '/invite#token=batcave-invite-2');
    let signedIn = false;
    const { router } = renderApp(
      '/invite',
      {
        'GET /auth/status': () => json(200, STATUS_OK),
        'GET /me': () => (signedIn ? me() : NOT_SIGNED_IN()),
        'POST /auth/invites/lookup': () => json(200, { username: 'alfred', role: 'editor', expires_at: '2030-01-01T00:00:00Z' }),
        'POST /auth/invites/accept': () => {
          signedIn = true;
          return json(200, { public_id: 'sess-3', expires_at: '2030-01-01T00:00:00Z' });
        },
      },
      { registry },
    );
    const user = userEvent.setup();
    await screen.findByText('alfred');
    await user.type(screen.getByLabelText(/^password/i), 'pennyworth-1');
    await user.type(screen.getByLabelText(/confirm password/i), 'pennyworth-1');
    await user.click(screen.getByRole('button', { name: 'Accept invite' }));

    expect(await screen.findByText('key for alfred')).toBeInTheDocument();
    expect(router.state.location.pathname).toBe('/invite');
    await user.click(screen.getByRole('button', { name: 'hold' }));
    expect(screen.getByRole('button', { name: 'Continue' })).toBeDisabled();
    await user.click(screen.getByRole('button', { name: 'release' }));
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByText('Home')).toBeInTheDocument();
    expect(router.state.location.pathname).toBe('/');
  });
});

describe('one-time tokens in the URL fragment', () => {
  it('reads the invite token, removes it with replaceState and sends it in the body', async () => {
    window.history.replaceState({ routerKey: 'keep' }, '', '/invite#token=batcave-invite-1');
    const replaceState = vi.spyOn(window.history, 'replaceState');
    let signedIn = false;
    const { server, router } = renderApp('/invite', {
      'GET /auth/status': () => json(200, STATUS_OK),
      'GET /me': () => (signedIn ? me() : NOT_SIGNED_IN()),
      'POST /auth/invites/lookup': () => json(200, { username: 'alfred', role: 'editor', expires_at: '2030-01-01T00:00:00Z' }),
      'POST /auth/invites/accept': () => {
        signedIn = true;
        return json(200, { public_id: 'sess-2', expires_at: '2030-01-01T00:00:00Z' });
      },
    });

    expect(await screen.findByText('alfred')).toBeInTheDocument();
    expect(window.location.hash).toBe('');
    expect(window.history.state).toEqual({ routerKey: 'keep' });
    expect(replaceState).toHaveBeenCalled();
    expect(String(replaceState.mock.calls.at(-1)?.[2])).not.toContain('token');

    const user = userEvent.setup();
    await user.type(screen.getByLabelText(/^password/i), 'pennyworth-1');
    await user.type(screen.getByLabelText(/confirm password/i), 'pennyworth-1');
    await user.click(screen.getByRole('button', { name: 'Accept invite' }));

    expect(await screen.findByText('Home')).toBeInTheDocument();
    expect(router.state.location.pathname).toBe('/');
    const posts = server.calls.filter((c) => c.method === 'POST');
    expect(posts[0].body).toEqual({ token: 'batcave-invite-1' });
    expect(posts[1].body).toEqual({ token: 'batcave-invite-1', password: 'pennyworth-1' });
    // The token never travels in a URL.
    expect(server.calls.every((c) => !c.url.includes('batcave-invite-1'))).toBe(true);
  });

  it('shows an empty state for an invite link with no token', async () => {
    renderApp('/invite', { 'GET /auth/status': () => json(200, STATUS_OK), 'GET /me': NOT_SIGNED_IN });
    expect(await screen.findByText(/missing its token/i)).toBeInTheDocument();
  });

  it('shows why a dead invite is dead', async () => {
    window.history.replaceState(null, '', '/invite#token=spent');
    renderApp('/invite', {
      'GET /auth/status': () => json(200, STATUS_OK),
      'GET /me': NOT_SIGNED_IN,
      'POST /auth/invites/lookup': () => coreProblem('POST /api/core/v1/auth/invites/lookup link-invalid'),
    });
    expect(await screen.findByText('the link is not valid')).toBeInTheDocument();
  });

  it('spends a temp-login link with the token alone, and with a new password only when one is typed', async () => {
    window.history.replaceState(null, '', '/login/temp#token=batcave-temp-1');
    let signedIn = false;
    const { server, router } = renderApp('/login/temp', {
      'GET /auth/status': () => json(200, STATUS_OK),
      'GET /me': () => (signedIn ? me() : NOT_SIGNED_IN()),
      'POST /auth/temp-login/consume': (c) => {
        if (!(c.body as { new_password?: string }).new_password) return coreProblem('POST /api/core/v1/auth/temp-login/consume reset-link-without-new-password');
        signedIn = true;
        return json(200, { public_id: 'sess-3', expires_at: '2030-01-01T00:00:00Z' });
      },
    });
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Continue' }));
    expect(await screen.findByText('the password must be at least 8 characters')).toBeInTheDocument();
    expect(window.location.hash).toBe('');

    await user.type(screen.getByLabelText(/new password/i), 'pennyworth-2');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByText('Home')).toBeInTheDocument();
    expect(router.state.location.pathname).toBe('/');
    const posts = server.calls.filter((c) => c.method === 'POST');
    expect(posts[0].body).toEqual({ token: 'batcave-temp-1' });
    expect(posts[1].body).toEqual({ token: 'batcave-temp-1', new_password: 'pennyworth-2' });
  });
});

describe('the 401 rule', () => {
  const signedInRoutes = (settings: Handler): Record<string, Handler> => ({
    'GET /auth/status': () => json(200, STATUS_OK),
    'GET /me': () => me(),
    'GET /settings': settings,
  });

  it('signs out to /login?return= on a session-ending 401 from a non-public call', async () => {
    const onSignedOut = vi.fn();
    // Stage 13 writes the same 401 expired body for every non-Public route (only
    // `instance` names the path); core records it on GET /me.
    const { router } = renderApp('/books', signedInRoutes(() => coreProblem('GET /api/core/v1/me expired-session')), {
      onSignedOut,
      library: <Probe />,
    });
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Reload settings' }));

    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeInTheDocument();
    expect(router.state.location.pathname).toBe('/login');
    expect(router.state.location.search).toBe('?return=%2Fbooks');
    expect(onSignedOut).toHaveBeenCalledTimes(1);
  });

  it('logout() posts, signs out and reports it', async () => {
    const onSignedOut = vi.fn();
    function LogoutButton() {
      const auth = useAuth();
      return <button onClick={() => void auth.logout()}>Log out</button>;
    }
    const { server, router } = renderApp(
      '/books',
      { 'GET /auth/status': () => json(200, STATUS_OK), 'GET /me': () => me(), 'POST /auth/logout': () => json(204) },
      { onSignedOut, library: <LogoutButton /> },
    );
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Log out' }));
    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeInTheDocument();
    expect(server.count('POST /auth/logout')).toBe(1);
    expect(router.state.location.pathname).toBe('/login');
    expect(onSignedOut).toHaveBeenCalledTimes(1);
  });
});

describe('a failed probe', () => {
  it('renders the server error and a working retry, not an endless spinner', async () => {
    let healthy = false;
    renderApp('/books', {
      // GET /auth/status has no failure of its own; stage 12's 503 is the one core sends.
      'GET /auth/status': () => (healthy ? json(200, STATUS_OK) : coreProblem('GET /api/core/v1/auth/status store-unavailable')),
      'GET /me': () => me(),
    });
    expect(await screen.findByText('Authentication unavailable')).toBeInTheDocument();
    expect(screen.queryByRole('status')).not.toBeInTheDocument();

    healthy = true;
    await userEvent.setup().click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('Library')).toBeInTheDocument();
  });

  it('renders a network failure with its message', async () => {
    renderApp('/books', {
      'GET /auth/status': () => {
        throw new TypeError('Failed to fetch');
      },
    });
    expect(await screen.findByText('Failed to fetch')).toBeInTheDocument();
    expect(screen.queryByRole('status')).not.toBeInTheDocument();
  });

  it('keeps a signed-in session when a later probe fails, and says so', async () => {
    let healthy = true;
    function RefreshButton() {
      const auth = useAuth();
      return <button onClick={() => void auth.refresh()}>Probe</button>;
    }
    renderApp('/books', {
      'GET /auth/status': () => (healthy ? json(200, STATUS_OK) : coreProblem('GET /api/core/v1/auth/status store-unavailable')),
      'GET /me': () => me(),
    }, { library: <RefreshButton /> });
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Probe' }));
    healthy = false;
    await user.click(screen.getByRole('button', { name: 'Probe' }));
    expect(await screen.findByText(/Authentication unavailable/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Probe' })).toBeInTheDocument();
  });
});

describe('requests', () => {
  it('probes status once on mount and aborts it on unmount', async () => {
    let signal: AbortSignal | undefined;
    const { unmount, server } = renderApp('/books', {
      'GET /auth/status': (_c, req) => {
        signal = req.signal;
        return new Promise<Response>(() => {});
      },
    });
    await waitFor(() => expect(signal).toBeDefined());
    expect(signal?.aborted).toBe(false);
    unmount();
    expect(signal?.aborted).toBe(true);
    expect(server.count('GET /auth/status')).toBe(1);
  });
});

describe('usePermission and useAction', () => {
  const books = {
    id: 'books',
    permissionsHints: { view: [], actions: { organize: 'books:library.organize' } },
  } as unknown as ModuleUI;

  function Perms({ list }: { list: Permission[] }) {
    return (
      <ul>
        {list.map((p) => (
          <PermLine key={p} p={p} />
        ))}
        <ActionLine action="organize" />
        <ActionLine action="nope" />
      </ul>
    );
  }
  function PermLine({ p }: { p: Permission }) {
    return <li>{`${p}=${String(usePermission(p))}`}</li>;
  }
  function ActionLine({ action }: { action: string }) {
    return <li>{`action:${action}=${String(useAction('books', action))}`}</li>;
  }

  it('follows rbac.Covers and fails closed', async () => {
    renderApp(
      '/books',
      { 'GET /auth/status': () => json(200, STATUS_OK), 'GET /me': () => me(['core:users.view', 'books:library.*']) },
      {
        library: (
          <ModulesHintsContext value={[books]}>
            <Perms list={['core:users.view', 'core:users.manage', 'books:library.edit.metadata', 'books:edit.metadata', 'weird:']} />
          </ModulesHintsContext>
        ),
      },
    );
    expect(await screen.findByText('core:users.view=true')).toBeInTheDocument();
    expect(screen.getByText('core:users.manage=false')).toBeInTheDocument();
    expect(screen.getByText('books:library.edit.metadata=true')).toBeInTheDocument();
    expect(screen.getByText('books:edit.metadata=false')).toBeInTheDocument();
    expect(screen.getByText('weird:=false')).toBeInTheDocument();
    expect(screen.getByText('action:organize=true')).toBeInTheDocument();
    expect(screen.getByText('action:nope=false')).toBeInTheDocument();
  });

  it('wildcard "<ns>:*" covers the whole namespace', async () => {
    renderApp(
      '/books',
      { 'GET /auth/status': () => json(200, STATUS_OK), 'GET /me': () => me(['core:*']) },
      { library: <Perms list={['core:users.manage', 'books:library.view']} /> },
    );
    expect(await screen.findByText('core:users.manage=true')).toBeInTheDocument();
    expect(screen.getByText('books:library.view=false')).toBeInTheDocument();
    expect(screen.getByText('action:organize=false')).toBeInTheDocument();
  });
});

describe('usePermission outside a signed-in session', () => {
  function Line() {
    return <p>{`core:users.view=${String(usePermission('core:users.view'))}`}</p>;
  }

  it('is false, not a crash, with no provider at all', () => {
    render(<Line />);
    expect(screen.getByText('core:users.view=false')).toBeInTheDocument();
  });
});

describe('the shell operation table', () => {
  const client = createShellClient({ buildId: 'test', shell: true, fetch: fakeServer({}).fetch });

  it.each([
    ['get', '/auth/status'],
    ['post', '/auth/login'],
    ['post', '/auth/setup'],
    ['post', '/auth/bootstrap'],
    ['get', '/auth/providers'],
    ['post', '/auth/invites/lookup'],
    ['post', '/auth/invites/accept'],
    ['post', '/auth/temp-login/consume'],
  ])('%s %s is public: a 401 there never ends a session', (method, path) => {
    expect(client.runtime.skipAuthRedirect(method, `${API}${path}`)).toBe(true);
  });

  it.each([
    ['get', '/me'],
    ['post', '/auth/logout'],
    ['get', '/settings/schema'],
    ['get', '/settings'],
    ['patch', '/settings'],
  ])('%s %s is not public', (method, path) => {
    expect(client.runtime.skipAuthRedirect(method, `${API}${path}`)).toBe(false);
  });

  it('lists every route once', () => {
    const keys = coreOperations.map((o) => `${o.method} ${o.path}`);
    expect(new Set(keys).size).toBe(keys.length);
  });
});
