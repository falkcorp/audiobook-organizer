// file: web/src/services/coreIdentity.ts
// guid: 8fd9bad9-c93f-4b8f-89a8-6784ad83471a

// ABO's identity calls on core's native routes under /api/core/v1 (F4-08 B8):
// sign-in, sign-up, the caller's own profile and password, user and
// invite administration, and the three public one-time-link routes. API keys are
// NOT here: they go through the books route (api.ts, /api/v1/auth/api-keys) so a
// key carries the books ambient scopes; a native /api/core/v1 key call would
// not. Every call goes through @mediacore/api-client's generated client, so the
// transport rules (credentials, the login-page bounce, the stale-build rule, the Problem
// envelope) are the client's, and core answers bare bodies (no `data` envelope).
//
// Nothing here logs, and no one-time token is ever placed in a URL: an invite or
// temp-login token travels in a request body only (07 section 7.4.3).
//
// A failed call throws an ApiError carrying the Problem's detail (else its first
// field message, else its title) as its message, the HTTP status, and the Problem as `data`, so the SPA's existing
// error handling (err.status, err.message) reads it unchanged.
//
// api.ts re-exports the account functions, so their importers did not change;
// the types they return are api.ts's (AuthUser, ...).

import {
  createCoreClient,
  readPageBuildId,
  type CoreClient,
  type Problem,
  type components,
} from '@mediacore/api-client';
import type {
  APIKeyKind,
  AdminUserSummary,
  AuthStatus,
  AuthUser,
  TempLoginTokenResponse,
} from './api';
import { ApiError } from './apiError';

type Schemas = components['schemas'];
type CoreUserBody = Schemas['core.User'];

/** core's list routes cap a page at 1000 (httpapi/page.go maxPageLimit); a list asks for the largest page and then keeps paging. */
const PAGE_LIMIT = 1000;

let client: CoreClient | undefined;

/** The identity client, built on first use so a test that stubs fetch before its first call is honoured. */
function core(): CoreClient {
  client ??= createCoreClient({ buildId: readPageBuildId(), shell: false });
  return client;
}

/** Drops the cached client; tests only. */
export function resetCoreIdentityClientForTest(): void {
  client = undefined;
}

/**
 * The text of a Problem: its detail; for a 422 validation_failed, which carries
 * its text only in errors[] (httpapi.Invalid sets no detail), the first field
 * message; else its title (the bare status text), else the caller's fallback.
 */
function problemMessage(problem: Problem | undefined, fallback: string): string {
  const fieldMessage = problem?.errors?.find((e) => e.message?.trim())?.message.trim();
  const text = problem?.detail?.trim() || fieldMessage || problem?.title?.trim();
  return text || fallback;
}

function retryAfterMs(response: Response): number | undefined {
  const seconds = Number(response.headers?.get?.('Retry-After'));
  return Number.isFinite(seconds) && seconds > 0 ? Math.round(seconds * 1000) : undefined;
}

interface Settled<T> {
  data?: T;
  error?: Problem;
  response: Response;
}

/** The body of a successful call, or an ApiError for any other outcome. */
async function body<T>(settled: Promise<Settled<T>>, fallback: string): Promise<T> {
  const { data, error, response } = await settled;
  if (!response.ok || data === undefined) {
    throw new ApiError(problemMessage(error, fallback), response.status, error, retryAfterMs(response));
  }
  return data;
}

/** A call whose success carries no body (204). */
async function done(settled: Promise<Settled<unknown>>, fallback: string): Promise<void> {
  const { error, response } = await settled;
  if (!response.ok) {
    throw new ApiError(problemMessage(error, fallback), response.status, error, retryAfterMs(response));
  }
}

/** One page of a core list: core's Page body (httpapi/page.go), `items` null when empty. */
interface ListPage<T> {
  items: T[] | null;
  total: number;
}

/**
 * Every item of a core list. A list route answers one page of at most 1000, so a
 * longer list is read page by page, by offset, until the server's `total` is
 * reached; an empty page also ends it, so a total that outruns the items cannot loop.
 */
async function allPages<T>(
  page: (offset: number) => Promise<Settled<ListPage<T>>>,
  fallback: string
): Promise<T[]> {
  const all: T[] = [];
  for (;;) {
    const got = await body(page(all.length), fallback);
    const items = got.items ?? [];
    all.push(...items);
    if (items.length === 0 || all.length >= got.total) return all;
  }
}

/** An absolute URL for a link core answered relative to the app's origin (`/invite#token=...`). */
export function absoluteLink(link: string): string {
  return new URL(link, window.location.origin).toString();
}

// --- The caller ------------------------------------------------------------

/**
 * Core reports `auth_disabled`, `has_users` and `setup_required`; the SPA's
 * AuthStatus keeps its own words. Core answers 401 to an anonymous caller
 * whenever authentication is on, even before the first account exists, so
 * sign-in is required exactly when auth is not disabled; before the first
 * account the sign-in page then offers setup (`bootstrap_ready`).
 */
export async function getAuthStatus(): Promise<AuthStatus> {
  const s = await body(core().GET('/api/core/v1/auth/status'), 'Failed to fetch auth status');
  return {
    has_users: s.has_users,
    auth_enabled: !s.auth_disabled,
    requires_auth: !s.auth_disabled,
    bootstrap_ready: s.setup_required,
  };
}

function authUserOf(user: CoreUserBody, permissions: readonly string[]): AuthUser {
  return {
    id: user.id,
    username: user.username,
    email: user.email ?? '',
    roles: user.roles ?? [],
    status: user.status,
    created_at: user.created_at,
    permissions: [...permissions],
  };
}

/**
 * The signed-in user with the permissions the server computed for this
 * session (GET /me lists the concrete scopes). A missing list is `[]`, which
 * fails closed.
 */
export async function getMe(): Promise<AuthUser> {
  const me = await body(core().GET('/api/core/v1/me'), 'Failed to fetch current user');
  return authUserOf(me.user, me.permissions ?? []);
}

export async function setupAdmin(payload: {
  username: string;
  password: string;
  email?: string;
  /** Required by core when the request is not from the host itself (the token file's contents). */
  bootstrap_token?: string;
}): Promise<{ user: AuthUser }> {
  const email = payload.email?.trim();
  const token = payload.bootstrap_token?.trim();
  const user = await body(
    core().POST('/api/core/v1/auth/setup', {
      body: { username: payload.username, password: payload.password, ...(email ? { email } : {}),
        ...(token ? { bootstrap_token: token } : {}),
      },
    }),
    'Failed to create admin account'
  );
  return { user: authUserOf(user, []) };
}

/** Signs in, then reads /me for the permissions the new session holds. */
export async function login(payload: {
  username: string;
  password: string;
  remember_me?: boolean;
}): Promise<{ user: AuthUser }> {
  await body(
    core().POST('/api/core/v1/auth/login', {
      body: {
        username: payload.username,
        password: payload.password,
        ...(payload.remember_me ? { remember: true } : {}),
      },
    }),
    'Failed to login'
  );
  return { user: await getMe() };
}

export async function logout(): Promise<void> {
  await done(core().POST('/api/core/v1/auth/logout'), 'Failed to logout');
}

export async function updateMe(payload: { email: string }): Promise<AuthUser> {
  await body(core().PATCH('/api/core/v1/me', { body: { email: payload.email } }), 'Failed to update profile');
  return getMe();
}

export async function changePassword(payload: {
  current_password: string;
  new_password: string;
}): Promise<void> {
  await done(
    core().PUT('/api/core/v1/me/password', {
      body: { current: payload.current_password, new: payload.new_password },
    }),
    'Failed to change password'
  );
}

/** The signed-in account as the profile page shows it. */
export interface MyAccount {
  id: string;
  username: string;
  email: string;
  roles: string[];
  created_at: string;
  has_password: boolean;
  /** How this browser signed in: `session`, `session_delegated`, `ext:cfaccess`, ... */
  method: string;
}

export async function getMyAccount(): Promise<MyAccount> {
  const { user, method } = await body(core().GET('/api/core/v1/me'), 'Failed to load your account');
  return {
    id: user.id,
    username: user.username,
    email: user.email ?? '',
    roles: user.roles ?? [],
    created_at: user.created_at,
    has_password: user.has_password,
    method,
  };
}

export type MySession = NonNullable<Schemas['core.Page_Session']['items']>[number];

export async function listMySessions(): Promise<MySession[]> {
  return allPages(
    (offset) =>
      core().GET('/api/core/v1/me/sessions', { params: { query: { limit: PAGE_LIMIT, offset } } }),
    'Failed to list your sessions'
  );
}

/** Signs one of the caller's sessions out. */
export async function revokeMySession(publicID: string): Promise<void> {
  await done(
    core().DELETE('/api/core/v1/me/sessions/{publicID}', { params: { path: { publicID } } }),
    'Failed to sign that session out'
  );
}

export type MySignIn = NonNullable<Schemas['core.SignIns']['sign_ins']>[number];

/** The caller's linked single-sign-on identities, and how many could not be read. */
export async function listMySignIns(): Promise<{ signIns: MySignIn[]; unreadable: number }> {
  const got = await body(core().GET('/api/core/v1/me/sign-ins'), 'Failed to list your sign-ins');
  return { signIns: got.sign_ins ?? [], unreadable: got.unreadable };
}

/** The ids of the enabled single-sign-on providers (empty when none is configured). */
export async function listAuthProviders(): Promise<string[]> {
  const data = await body(core().GET('/api/core/v1/auth/providers'), 'Failed to list sign-in providers');
  return (data.providers ?? []).map((p) => p.id);
}

/** Where the browser goes to start single sign-on with a provider (a navigation, not a fetch). */
export function oidcStartPath(providerId: string): string {
  return `/api/core/v1/auth/oidc/${encodeURIComponent(providerId)}/start`;
}

// --- Users -----------------------------------------------------------------

function adminUserOf(u: CoreUserBody): AdminUserSummary {
  return {
    id: u.id,
    username: u.username,
    email: u.email ?? '',
    status: u.status,
    roles: u.roles ?? [],
    created_at: u.created_at,
    ...(u.merged_into_user_id ? { merged_into_user_id: u.merged_into_user_id } : {}),
  };
}

export async function listAdminUsers(): Promise<AdminUserSummary[]> {
  const users = await allPages(
    (offset) => core().GET('/api/core/v1/users', { params: { query: { limit: PAGE_LIMIT, offset } } }),
    'Failed to list users'
  );
  return users.map(adminUserOf);
}

/** Disables an account. The server refuses to disable the last admin. */
export async function disableUser(id: string): Promise<void> {
  await body(core().POST('/api/core/v1/users/{id}/disable', { params: { path: { id } } }), 'Failed to deactivate user');
}

/** Enables an account. The server answers 409 `merged_away` for an account that was merged into another. */
export async function enableUser(id: string): Promise<void> {
  await body(core().POST('/api/core/v1/users/{id}/enable', { params: { path: { id } } }), 'Failed to reactivate user');
}

/** A one-time link that lets the user choose a new password. Shown once; the URL is absolute. */
export async function createPasswordResetLink(id: string): Promise<string> {
  const made = await body(
    core().POST('/api/core/v1/users/{id}/reset-password', { params: { path: { id } } }),
    'Failed to reset password'
  );
  return absoluteLink(made.link);
}

/** A one-time link that signs the user in. Shown once. */
export async function createTempLoginToken(userID: string): Promise<TempLoginTokenResponse> {
  const made = await body(
    core().POST('/api/core/v1/users/{id}/temp-login', { params: { path: { id: userID } } }),
    'Failed to mint temp-login link'
  );
  return { login_url: absoluteLink(made.link) };
}

export async function listRoleNames(): Promise<string[]> {
  const roles = await allPages(
    (offset) => core().GET('/api/core/v1/roles', { params: { query: { limit: PAGE_LIMIT, offset } } }),
    'Failed to list roles'
  );
  return roles.map((r) => r.name);
}

// --- Invites ---------------------------------------------------------------
//
// Listing and revoking pending invites is NOT here: those two calls go through the
// books routes (services/booksInvites.ts), whose reach is HEAD's (users.manage by any
// method, or auth off). Core's native list and delete need a signed-in user, and their
// 401 under auth-off ends the session in the shared client.

export interface PendingInvite {
  id: string;
  username: string;
  email?: string;
  role: string;
  created_by: string;
  created_at: string;
  expires_at: string;
}

export interface CreatedInvite {
  /** The absolute one-time link (`/invite#token=...`); shown once, never listed again. */
  link: string;
  invite: PendingInvite;
}

export async function createInvite(input: { username: string; role: string; email?: string }): Promise<CreatedInvite> {
  const email = input.email?.trim();
  const made = await body(
    core().POST('/api/core/v1/users/invites', {
      body: { username: input.username, role: input.role, ...(email ? { email } : {}) },
    }),
    'Failed to create invite'
  );
  return { link: absoluteLink(made.link), invite: made.invite };
}

/** What an invitation link is for. The token goes in the body, never a URL. */
export interface InvitePreview {
  username: string;
  email?: string;
  role: string;
  expires_at: string;
  /** Books-side hints core's lookup does not carry; absent today (B10s feeds them). */
  email_login?: boolean;
  phone_app_token?: boolean;
}

/** The one-time phone-app key the claim answers with (a books feature; shown once, kept in state only). */
export interface PhoneAppKey {
  status: 'issued' | 'unavailable';
  client_id?: string;
  client_secret?: string;
  id_header?: string;
  secret_header?: string;
  message?: string;
}

export async function lookupInvite(token: string): Promise<InvitePreview> {
  return body(core().POST('/api/core/v1/auth/invites/lookup', { body: { token } }), 'Could not load the invitation');
}

/**
 * Accepts an invitation and opens its session (the cookie); the page then reloads into the app.
 * Core's answer carries no phone-app key: the guest's key is claimed by a separate call
 * (services/phoneKeyClaim.ts) once this one has succeeded.
 */
export async function acceptInvite(token: string, password: string): Promise<void> {
  await body(
    core().POST('/api/core/v1/auth/invites/accept', { body: { token, password } }),
    'Could not accept the invitation'
  );
}

/** Spends a temp-login link and opens its session (the cookie). */
export async function consumeTempLogin(token: string, newPassword?: string): Promise<void> {
  await body(
    core().POST('/api/core/v1/auth/temp-login/consume', {
      body: { token, ...(newPassword ? { new_password: newPassword } : {}) },
    }),
    'Could not sign in with this link'
  );
}

// --- Key switches ----------------------------------------------------------

const KEY_BLOCK_PREFIX = 'core.auth.apikey.block.';

/** Which kinds of key the server refuses. Rejects for a caller who may not read core's settings. */
export async function getBlockedKeyKinds(): Promise<Record<APIKeyKind, boolean>> {
  const settings = await body(core().GET('/api/core/v1/settings'), 'Failed to read the key switches');
  const on = (kind: APIKeyKind) => {
    const state = settings[KEY_BLOCK_PREFIX + kind];
    if (!state) throw new Error('This server has no key switches');
    return state.effective === true;
  };
  return {
    personal: on('personal'),
    ai: on('ai'),
    bootstrap: on('bootstrap'),
    startup: on('startup'),
    imported: on('imported'),
  };
}

export async function setKeyKindBlocked(kind: APIKeyKind, blocked: boolean): Promise<void> {
  await body(
    core().PATCH('/api/core/v1/settings', { body: { set: { [KEY_BLOCK_PREFIX + kind]: blocked } } }),
    'Failed to change the key switch'
  );
}
