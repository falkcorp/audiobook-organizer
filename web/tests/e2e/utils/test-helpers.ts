// file: web/tests/e2e/utils/test-helpers.ts
// guid: a1b2c3d4-e5f6-7890-abcd-e1f2a3b4c5d6

import { expect, Page } from '@playwright/test';

/**
 * The health probe's URL: books' /health (OPS-27), the only health path since
 * F8-04a deleted its two aliases under /api. Anchored so a module's own
 * `.../health` route (a plugin's, an integration's) is never answered by it.
 */
export const HEALTH_URL = /^https?:\/\/[^/]+\/health(?:\?.*)?$/;
import { BOOKS_PERMISSIONS } from '../../../src/generated/permissions';
import { manifest as booksManifest } from '../../../src/modules/books/manifest.gen';
import { SHELL_APP_ID } from '../../../src/shellAppId';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import {
  CORE_TASKS,
  coreRunBody,
  coreStartedBody,
  coreTimelineBody,
  defIdOfKind,
  startedKindOf,
} from './coreTasks';
import { coreAuthMockInstalled } from './mockCoreAuth';
import { mockCoreEvents } from './mockCoreEvents';

// Re-export setup mode helpers for convenience
export {
  setupPhase1ApiDriven,
  setupPhase2Interactive,
} from './setup-modes';

export interface MockMetadataSource {
  id: string;
  name: string;
  enabled: boolean;
  priority: number;
  requires_auth: boolean;
  credentials: Record<string, string>;
}

export interface MockConfig {
  root_dir: string;
  database_path: string;
  database_type: string;
  playlist_dir: string;
  organization_strategy: string;
  scan_on_startup: boolean;
  auto_organize: boolean;
  folder_naming_pattern: string;
  file_naming_pattern: string;
  create_backups: boolean;
  enable_disk_quota: boolean;
  disk_quota_percent: number;
  enable_user_quotas: boolean;
  metadata_sources: MockMetadataSource[];
  enable_ai_parsing: boolean;
  openai_api_key: string;
  concurrent_scans: number;
  purge_soft_deleted_after_days: number;
  purge_soft_deleted_delete_files: boolean;
  log_level: string;
  supported_extensions: string[];
  exclude_patterns?: string[];
  ai_backend?: {
    embedding_mode?: string;
    llm_mode?: string;
    local_base_url?: string;
    local_embedding_model?: string;
    local_llm_model?: string;
  };
}

interface MockImportPath {
  id: number;
  path: string;
  book_count: number;
}

/** One archive as core's GET /api/core/v1/backups lists it (backuphttp archiveDTO). */
interface MockBackup {
  id: string;
  name: string;
  size: number;
  created_at: string;
  format: string;
  provenance: string;
  reason?: string;
}

interface MockBlockedHash {
  hash: string;
  reason: string;
  created_at: string;
}

interface MockFilesystemItem {
  name: string;
  path: string;
  is_dir: boolean;
  size?: number;
  mod_time?: number;
  excluded: boolean;
}

interface MockFilesystemEntry {
  path: string;
  items: MockFilesystemItem[];
  disk_info?: {
    exists: boolean;
    readable: boolean;
    writable: boolean;
    total_bytes?: number;
    free_bytes?: number;
    library_bytes?: number;
  };
}

interface MockOperationLog {
  id: string;
  level: string;
  message: string;
  created_at: string;
  details?: string;
}

interface MockOperation {
  id: string;
  type: string;
  status: string;
  progress: number;
  total: number;
  message?: string;
  created_at: string;
  folder_path?: string;
  error_message?: string;
}

interface MockActiveOperation {
  id: string;
  type: string;
  status: string;
  progress: number;
  total: number;
  message: string;
  folder_path?: string;
}

interface MockITunesValidation {
  total_tracks: number;
  audiobook_tracks: number;
  files_found: number;
  files_missing: number;
  missing_paths?: string[];
  duplicate_count: number;
  estimated_import_time: string;
}

interface MockITunesImportStatus {
  operation_id: string;
  status: string;
  progress: number;
  message: string;
  total_books?: number;
  processed?: number;
  imported?: number;
  linked?: number;
  skipped?: number;
  failed?: number;
  errors?: string[];
}

interface MockITunesState {
  validation?: MockITunesValidation;
  importStatus?: MockITunesImportStatus;
  /** GET /itunes/books count: books already linked to iTunes. Default 0. */
  linkedBookCount?: number;
}

export interface MockAuthUser {
  id: string;
  username: string;
  email: string;
  roles: string[];
  status: string;
  created_at: string;
}

interface MockAuthSession {
  id: string;
  user_id: string;
  expires_at: string;
  ip_address?: string;
  user_agent?: string;
  revoked?: boolean;
  created_at: string;
  current?: boolean;
}

export interface MockAuthState {
  auth_enabled?: boolean;
  has_users?: boolean;
  requires_auth?: boolean;
  bootstrap_ready?: boolean;
  login_username?: string;
  login_password?: string;
  currentUser?: MockAuthUser | null;
  sessions?: MockAuthSession[];
}

interface ResolvedMockAuthState {
  auth_enabled: boolean;
  has_users: boolean;
  requires_auth: boolean;
  bootstrap_ready: boolean;
  login_username: string;
  login_password: string;
  currentUser: MockAuthUser | null;
  sessions: MockAuthSession[];
}

interface MockFailures {
  getBooks?: number | 'timeout';
  searchBooks?: number | 'timeout';
  getConfig?: number;
  updateConfig?: number;
  openaiTest?: number;
  createBackup?: number;
  listBackups?: number;
  restoreBackup?: number;
  deleteBackup?: number;
  blockedHashes?: number;
  filesystem?: number;
  importFile?: number | 'timeout';
  operationsActive?: number;
  operationLogs?: number;
}

export interface MockAuthorDedupGroup {
  canonical: { id: number; name: string };
  variants: Array<{ id: number; name: string }>;
  book_count: number;
  suggested_name?: string;
  split_names?: string[];
  is_production_company?: boolean;
}

export interface MockSeriesDupGroup {
  canonical: { id: number; name: string };
  variants: Array<{ id: number; name: string }>;
  book_count: number;
  books?: Array<{ id: string; title: string; series_name?: string }>;
}

export interface MockApiOptions {
  books?: TestBook[];
  config?: Partial<MockConfig>;
  importPaths?: MockImportPath[];
  backups?: MockBackup[];
  blockedHashes?: MockBlockedHash[];
  filesystem?: Record<string, MockFilesystemEntry>;
  operations?: {
    active?: MockActiveOperation[];
    history?: MockOperation[];
    logs?: Record<string, MockOperationLog[]>;
    /**
     * Rows served by core's `GET /api/core/v1/tasks/timeline` — the only
     * source the Activity page's "Active Operations" section reads. Written as
     * OperationV2 rows (def_id / status / progress_current / progress_message);
     * the mock turns each into a core run (utils/coreTasks.coreRunFrom).
     */
    timeline?: Array<Record<string, unknown>>;
  };
  /** Rows served by `GET /api/v1/activity` (the Activity page feed). */
  activity?: Array<Record<string, unknown>>;
  itunes?: MockITunesState;
  auth?: MockAuthState;
  failures?: MockFailures;
  systemStatus?: Record<string, unknown>;
  authorDedup?: { groups: MockAuthorDedupGroup[]; needs_refresh?: boolean };
  seriesDedup?: { groups: MockSeriesDupGroup[]; total_series?: number };
  /** Rows for GET /dedup/stats — the Duplicates lane of /review fetches this on mount. */
  dedupStats?: Array<{ entity_type: string; layer: string; status: string; count: number }>;
  /** Rows for GET /dedup/candidates — also fetched on mount by the Duplicates lane. */
  dedupCandidates?: unknown[];
  /** GET /api/v1/ai/backends/status: one row per enabled local ai instance. */
  aiBackendsStatus?: { backends: MockAIBackendStatus[] };
  /**
   * Integration instances served by core's /api/core/v1/integrations routes, by
   * kind, beyond the ones seeded from the config fixture (metadata_sources seeds
   * kind metadata; openai_api_key seeds ai/openai's api_key).
   */
  integrations?: Partial<Record<MockIntegrationKind, MockIntegrationInstance[]>>;
}

export interface MockAIBackendStatus {
  ref: string;
  name?: string;
  url?: string;
  reachable: boolean;
  error?: string;
  embedding_model?: { name: string; pulled: boolean };
  llm_model?: { name: string; pulled: boolean };
}

export type MockIntegrationKind = 'ai' | 'metadata' | 'download' | 'notify';

/** One instance as core's integration routes answer it (core.IntegrationInstance). */
export interface MockIntegrationInstance {
  kind: MockIntegrationKind;
  id: string;
  adapter: string;
  name: string;
  enabled: boolean;
  priority: number;
  origin: string;
  local: boolean;
  settings: Record<string, unknown>;
  secrets_set: Record<string, boolean>;
  limits: Record<string, unknown>;
  version: number;
  stored: boolean;
  locked?: Record<string, string>;
}

/** The secret field of a metadata source's instance (books.hardcover takes a token). */
const metadataSecretField = (id: string) => (id === 'hardcover' ? 'api_token' : 'api_key');

/**
 * The instances the mock serves at setup: the config fixture's metadata
 * sources and OpenAI key become the instances that own them since the F7-09
 * flip, then options.integrations is added (an instance of the same kind/id
 * replaces the seeded one).
 */
export function seedIntegrations(
  config: MockConfig,
  extra: MockApiOptions['integrations'] = {}
): Record<MockIntegrationKind, MockIntegrationInstance[]> {
  const base = (
    kind: MockIntegrationKind,
    id: string,
    adapter: string,
    name: string,
    priority: number
  ): MockIntegrationInstance => ({
    kind,
    id,
    adapter,
    name,
    enabled: true,
    priority,
    origin: 'operator',
    local: false,
    settings: {},
    secrets_set: {},
    limits: {},
    version: 1,
    stored: true,
  });
  const out: Record<MockIntegrationKind, MockIntegrationInstance[]> = {
    metadata: (config.metadata_sources ?? []).map((src) => {
      const field = metadataSecretField(src.id);
      const saved = Object.values(src.credentials ?? {}).some((v) => v !== '');
      return {
        ...base('metadata', src.id, `books.${src.id}`, src.name, src.priority),
        enabled: src.enabled,
        secrets_set: saved ? { [field]: true } : {},
      };
    }),
    ai: [
      {
        ...base('ai', 'openai', 'core.openai_compat', 'OpenAI', 0),
        settings: { url: 'https://api.openai.com/v1' },
      },
    ],
    download: [],
    notify: [],
  };
  for (const [kind, list] of Object.entries(extra ?? {}) as Array<
    [MockIntegrationKind, MockIntegrationInstance[]]
  >) {
    for (const inst of list) {
      out[kind] = [...out[kind].filter((i) => i.id !== inst.id), JSON.parse(JSON.stringify(inst))];
    }
  }
  return out;
}

export interface TestBook {
  id: string;
  title: string;
  author_name?: string;
  series_name?: string | null;
  series_position?: number | null;
  library_state: string;
  marked_for_deletion: boolean;
  language?: string;
  file_path: string;
  file_hash: string;
  original_file_hash: string;
  organized_file_hash?: string | null;
  created_at: string;
  updated_at: string;
  duration?: number;
  file_size?: number;
  publisher?: string;
  description?: string;
  audiobook_release_year?: number;
  print_year?: number;
  quality?: string;
  bitrate?: number;
  codec?: string;
  sample_rate?: number;
  format?: string;
  version_group_id?: string;
  version_notes?: string;
  is_primary_version?: boolean;
  fetch_metadata_error?: boolean;
  fetch_metadata_delay_ms?: number;
  organize_error?: string;
  force_update_required?: boolean;
}

/**
 * Mock the page's event streams so no test opens a real one.
 *
 * Two kinds exist and each has its own mock. The operations SSE
 * (`/api/v1/operations/events`, api.ts openOperationsSSE) is a native
 * `EventSource`, replaced here by a MockEventSource. The app's main stream,
 * `GET /api/core/v1/events`, is a fetch plus a ReadableStream, which
 * a window.EventSource mock never sees: `mockCoreEvents` answers it. Calling
 * this installs both, so every spec that mocks the page's streams through this
 * helper (setupMockApi, setup-modes) gets the second one too; it is safe to
 * call more than once per page.
 */
export async function mockEventSource(page: Page) {
  await mockCoreEvents(page);
  await page.addInitScript(() => {
    class MockEventSource {
      static instances: MockEventSource[] = [];
      url: string;
      onopen: ((event: Event) => void) | null = null;
      onerror: ((event: Event) => void) | null = null;
      onmessage: ((event: MessageEvent) => void) | null = null;
      constructor(url: string) {
        this.url = url;
        MockEventSource.instances.push(this);
        window.setTimeout(() => {
          if (this.onopen) {
            this.onopen(new Event('open'));
          }
        }, 0);
      }
      addEventListener() {}
      removeEventListener() {}
      close() {}
      emitOpen() {
        if (this.onopen) {
          this.onopen(new Event('open'));
        }
      }
      emitError() {
        if (this.onerror) {
          this.onerror(new Event('error'));
        }
      }
      emitMessage(data: Record<string, unknown>) {
        if (this.onmessage) {
          const event = new MessageEvent('message', {
            data: JSON.stringify(data),
          });
          this.onmessage(event);
        }
      }
    }
    (window as unknown as { EventSource: typeof EventSource }).EventSource =
      MockEventSource as unknown as typeof EventSource;
    (window as unknown as { __mockEventSource: typeof MockEventSource })
      .__mockEventSource = MockEventSource;
  });
}

/**
 * Skip welcome wizard
 */
export async function skipWelcomeWizard(page: Page) {
  await page.addInitScript(() => {
    localStorage.setItem('welcome_wizard_completed', 'true');
  });
}

/**
 * Setup mock API routes using page.route() for reliable interception
 * This approach works across page navigations, unlike addInitScript()
 * Use this INSTEAD of setupMockApi for Phase 2 tests
 *
 * @param page - Playwright test page object
 * @param options - Mock API options
 */
/** Secrets the key-shaped /config serves as status, never as a value. */
const MOCK_SECRET_KEYS = ['openai_api_key', 'acoustid_api_key'];

/** Keys PUT /config no longer accepts (unknown since the F7-09 flip): the whole save is refused. */
const CONFIG_REFUSED_KEYS = ['metadata_sources', 'protected_paths'];

/**
 * Credentials an integration instance owns since the F7-09 flip: PUT /config
 * refuses them with 422 naming the instance route (R12).
 */
const CONFIG_INSTANCE_SECRETS: Record<string, string> = {
  openai_api_key: 'ai/openai',
  google_books_api_key: 'metadata/google-books',
  hardcover_api_token: 'metadata/hardcover',
  deluge_web_password: 'download/deluge',
  smtp_password: 'notify/email',
};

/** The refusal PUT /config answers for body, or null when the server would take it. */
export function configUpdateRefusal(body: {
  set?: Record<string, unknown>;
  unset?: string[];
}): { status: number; error: string } | null {
  const named = [...Object.keys(body.set ?? {}), ...(body.unset ?? [])];
  for (const key of named) {
    if (CONFIG_REFUSED_KEYS.includes(key)) {
      return { status: 400, error: `unknown setting ${key}` };
    }
    const owner = CONFIG_INSTANCE_SECRETS[key];
    if (owner) {
      const [kind, id] = owner.split('/');
      return {
        status: 422,
        error: `${key} is no longer a setting: set it with PUT /api/core/v1/integrations/${kind}/instances/${id}`,
      };
    }
  }
  return null;
}

/**
 * GET /api/v1/config as the server answers it: one entry per setting. A secret
 * carries only whether it is set; a metadata source's credentials keep their
 * key names with blank values (and are left out when there are none).
 */
export function configToView(config: object) {
  // metadata_sources and protected_paths are integration/library state since
  // the F7-09 flip: GET /config does not serve them.
  const keys = Object.entries(config as Record<string, unknown>)
    .filter(([name]) => !CONFIG_REFUSED_KEYS.includes(name))
    .map(([name, value]) => {
    if (MOCK_SECRET_KEYS.includes(name)) {
      return { name, class: 's', secret: { set: Boolean(value), source: 'stored' } };
    }
    return { name, class: 'k', value };
  });
  return { generation: 1, keys, naming_pattern_tokens: [] as string[] };
}

/**
 * PUT /api/v1/config: {set, unset}, once configUpdateRefusal has let it through.
 * A books secret (acoustid_api_key) is stored, or cleared by unset.
 */
export function applyConfigUpdate(
  config: Record<string, unknown>,
  body: { set?: Record<string, unknown>; unset?: string[] }
) {
  for (const [name, value] of Object.entries(body.set ?? {})) {
    const segs = name.split('.');
    let node = config;
    for (const seg of segs.slice(0, -1)) {
      if (typeof node[seg] !== 'object' || node[seg] === null) node[seg] = {};
      node = node[seg] as Record<string, unknown>;
    }
    node[segs[segs.length - 1]] = value;
  }
  for (const name of body.unset ?? []) {
    if (MOCK_SECRET_KEYS.includes(name)) config[name] = '';
  }
}

export async function setupMockApiRoutes(
  page: Page,
  options: MockApiOptions = {}
) {
  // Store mock state in page context so it persists
  const mockState = {
    books: options.books || [],
    config: buildConfig(options.config),
    systemStatus: buildSystemStatus(options.systemStatus),
    importPaths: options.importPaths || [],
    backups: options.backups || [],
    blockedHashes: options.blockedHashes || [],
    filesystem: JSON.parse(JSON.stringify(options.filesystem || {})),
    operations: JSON.parse(JSON.stringify(options.operations || {})) as Record<string, unknown>,
    activity: JSON.parse(JSON.stringify(options.activity || [])) as Array<Record<string, unknown>>,
    itunes: options.itunes || {},
    auth: buildAuthState(options.auth),
    failures: options.failures || {},
    authorDedup: options.authorDedup || { groups: [] },
    seriesDedup: options.seriesDedup || { groups: [], total_series: 0 },
    dedupStats: options.dedupStats || [],
    dedupCandidates: options.dedupCandidates || [],
    aiBackendsStatus: JSON.parse(
      JSON.stringify(options.aiBackendsStatus ?? { backends: [] })
    ) as { backends: MockAIBackendStatus[] },
    integrations: {} as Record<MockIntegrationKind, MockIntegrationInstance[]>,
  };
  mockState.integrations = seedIntegrations(mockState.config, options.integrations);

  // Use addInitScript to set localStorage and basic state
  // This is lightweight and runs before page navigation
  await page.addInitScript(() => {
    localStorage.setItem('welcome_wizard_completed', 'true');
  });

  // The health probe (books' /health, OPS-27): outside /api since F8-04a
  // deleted its two aliases there, so it has its own route.
  await page.route(HEALTH_URL, (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'ok' }) })
  );

  // Set up route-based interception for ALL API calls
  // This persists across page navigations. Core's identity routes live under
  // /api/core/v1 (F4-08 B8), so the pattern covers both prefixes.
  await page.route(/\/api\/(core\/)?v1\//, async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const pathname = url.pathname;
    const method = request.method();
    // Core's task routes stay here even with the core auth mock installed: the
    // operation fixtures live in this mock's state.
    if (
      pathname.startsWith('/api/core/') &&
      !pathname.startsWith(`${CORE_TASKS}/`) &&
      !pathname.startsWith('/api/core/v1/integrations/') &&
      pathname !== '/api/core/v1/library/browse' &&
      coreAuthMockInstalled.has(page)
    ) {
      return route.fallback();
    }
    console.log(`[Mock API] ${method} ${pathname}`);

    /**
     * Serialise a mock response, adding the `{ data: ... }` envelope the real
     * API returns.
     *
     * 80 endpoints in `src/services/api.ts` read `body.data`. Wave 2 (#2191)
     * hand-wrapped eight of them and the specs covering those went green; the
     * rest were never audited, and an unwrapped handler leaves `body.data`
     * undefined so the page renders nothing and every assertion fails. That is
     * the single biggest cause in the 146-failure backlog.
     *
     * Wrapping here rather than per-handler is safe because the envelope is
     * ADDITIVE: `{ ...body, data: body }` keeps every top-level key, so a
     * reader doing `body.items` and a reader doing `body.data.items` both work.
     * `data` points at the pre-spread object, so there is no self-reference for
     * JSON.stringify to choke on.
     *
     * Two deliberate exclusions:
     *  - Arrays. Spreading an array into an object yields `{0: ..., 1: ...}`
     *    and breaks any `body.map(...)` reader.
     *  - Bodies that already carry a `data` key, so hand-wrapped handlers and
     *    error payloads are left exactly as they are.
     */
    const jsonResponse = (body: unknown, status = 200) => {
      const envelope =
        body && typeof body === 'object' && !Array.isArray(body) && !('data' in body)
          ? { ...(body as Record<string, unknown>), data: body }
          : body;
      return {
        status,
        contentType: 'application/json',
        body: JSON.stringify(envelope),
      };
    };

    // Failure injection helpers
    const maybeTimeout = (failure: number | string | undefined) => {
      if (failure === 'timeout') {
        return route.fulfill(jsonResponse({ error: 'Request timeout' }, 504));
      }
      return null;
    };
    const maybeFailStatus = (failure: number | string | undefined, message: string) => {
      if (typeof failure === 'number') {
        return route.fulfill(jsonResponse({ error: message }, failure));
      }
      return null;
    };

    // Auth endpoints: core's native identity routes (F4-08 B8), bare bodies, Problem errors.
    const coreProblem = (status: number, code: string, detail: string) => ({
      status,
      contentType: 'application/problem+json',
      body: JSON.stringify({ type: 'about:blank', title: detail, status, code, detail }),
    });
    const coreUser = (u: MockAuthUser) => ({
      id: u.id,
      username: u.username,
      email: u.email,
      roles: u.roles,
      status: u.status,
      created_at: u.created_at,
      updated_at: u.created_at,
      email_verified: false,
      has_password: true,
      password_reset_required: false,
      sign_in_restricted: false,
    });

    if (pathname === '/api/core/v1/auth/status' && method === 'GET') {
      return route.fulfill(
        jsonResponse({
          has_users: mockState.auth.has_users,
          auth_disabled: !mockState.auth.requires_auth,
          setup_required: mockState.auth.bootstrap_ready,
        })
      );
    }

    if (pathname === '/api/core/v1/auth/providers' && method === 'GET') {
      return route.fulfill(jsonResponse({ providers: [] }));
    }

    if (pathname === '/api/core/v1/auth/setup' && method === 'POST') {
      if (mockState.auth.has_users) {
        return route.fulfill(coreProblem(403, 'setup_closed', 'initial setup already completed'));
      }

      const body =
        (request.postDataJSON() as {
          username?: string;
          email?: string;
          password?: string;
        }) || {};
      const username = (body.username || '').trim();
      const password = body.password || '';
      if (!username || password.length < 8) {
        return route.fulfill(
          coreProblem(400, 'bad_request', 'username and password (min 8 chars) are required')
        );
      }

      const now = new Date().toISOString();
      mockState.auth.currentUser = {
        id: 'user-admin',
        username,
        email: (body.email || `${username}@local`).trim(),
        roles: ['admin'],
        status: 'active',
        created_at: now,
      };
      mockState.auth.login_username = username;
      mockState.auth.login_password = password;
      mockState.auth.has_users = true;
      mockState.auth.requires_auth = true;
      mockState.auth.bootstrap_ready = false;

      return route.fulfill(jsonResponse(coreUser(mockState.auth.currentUser), 201));
    }

    if (pathname === '/api/core/v1/auth/login' && method === 'POST') {
      const body =
        (request.postDataJSON() as { username?: string; password?: string }) ||
        {};
      const username = (body.username || '').trim();
      const password = body.password || '';
      if (!username || !password) {
        return route.fulfill(
          coreProblem(400, 'bad_request', 'username and password are required')
        );
      }
      if (
        username !== mockState.auth.login_username ||
        password !== mockState.auth.login_password
      ) {
        return route.fulfill(
          coreProblem(401, 'invalid_credentials', 'invalid credentials')
        );
      }

      if (!mockState.auth.currentUser) {
        mockState.auth.currentUser = {
          id: 'user-admin',
          username,
          email: `${username}@local`,
          roles: ['admin'],
          status: 'active',
          created_at: new Date().toISOString(),
        };
      }

      const sessionId = `session-${Date.now()}`;
      const session = {
        id: sessionId,
        user_id: mockState.auth.currentUser.id,
        expires_at: new Date(Date.now() + 24 * 60 * 60 * 1000).toISOString(),
        ip_address: '127.0.0.1',
        user_agent: 'playwright',
        revoked: false,
        created_at: new Date().toISOString(),
        current: true,
      };
      mockState.auth.sessions = [
        session,
        ...mockState.auth.sessions.map((existing) => ({
          ...existing,
          current: false,
        })),
      ];
      mockState.auth.has_users = true;
      mockState.auth.requires_auth = true;
      mockState.auth.bootstrap_ready = false;

      return route.fulfill(
        jsonResponse({ public_id: sessionId, expires_at: session.expires_at })
      );
    }

    if (pathname === '/api/core/v1/me' && method === 'GET') {
      if (mockState.auth.currentUser) {
        // A signed-in admin holds every books scope (the list /me reports). Core's /me always
        // names a user: with nobody signed in it answers 401, never a null user.
        return route.fulfill(
          jsonResponse({
            user: coreUser(mockState.auth.currentUser),
            permissions: Object.values(BOOKS_PERMISSIONS),
            method: 'session',
            owner_verified: false,
          })
        );
      }
      return route.fulfill(coreProblem(401, 'authentication_required', 'sign in'));
    }

    if (pathname === '/api/core/v1/auth/logout' && method === 'POST') {
      mockState.auth.currentUser = null;
      mockState.auth.sessions = [];
      return route.fulfill({ status: 204 });
    }

    if (pathname === '/api/v1/auth/sessions' && method === 'GET') {
      if (!mockState.auth.currentUser) {
        return route.fulfill(jsonResponse({ error: 'not authenticated' }, 401));
      }
      return route.fulfill(
        jsonResponse({
          sessions: mockState.auth.sessions,
        })
      );
    }

    if (pathname.match(/\/api\/v1\/auth\/sessions\/[^/]+$/) && method === 'DELETE') {
      if (!mockState.auth.currentUser) {
        return route.fulfill(jsonResponse({ error: 'not authenticated' }, 401));
      }
      const sessionId = pathname.split('/').pop() || '';
      mockState.auth.sessions = mockState.auth.sessions.filter(
        (session) => session.id !== sessionId
      );
      return route.fulfill(jsonResponse({}, 204));
    }

    // System status
    if (pathname === '/api/v1/system/status') {
      const librarySize = mockState.books.reduce(
        (sum, book) => sum + (book.file_size || 0),
        0
      );
      const totalBooks = mockState.books.length;
      const diskTotal =
        (mockState.systemStatus as { disk_total_bytes?: number })
          .disk_total_bytes || 500 * 1024 * 1024 * 1024;

      // The frontend api layer (getSystemStatus) unwraps a { data: ... }
      // envelope; keep top-level fields too for any legacy consumers.
      const statusPayload = {
        ...mockState.systemStatus,
        status: 'ok',
        library: {
          book_count: totalBooks,
          folder_count: 1,
          total_size: librarySize,
        },
        import_paths: {
          folder_count: mockState.importPaths.length,
          book_count: mockState.books.filter((b: Record<string, unknown>) => b.library_state === 'import').length,
        },
        operations: { recent: (mockState.operations as { history?: unknown[] }).history || [] },
        library_book_count: totalBooks,
        import_book_count: mockState.books.filter((b: Record<string, unknown>) => b.library_state === 'import').length,
        total_book_count: totalBooks,
        library_size_bytes: librarySize,
        total_size_bytes: librarySize,
        disk_used_bytes: librarySize,
        disk_free_bytes: Math.max(0, diskTotal - librarySize),
      };
      return route.fulfill(
        jsonResponse({ ...statusPayload, data: statusPayload })
      );
    }

    // System storage (statfs of the data volume) — the Dashboard prefers this
    // endpoint over system/status disk fields, so mock it from the same state.
    if (pathname === '/api/v1/system/storage') {
      const librarySize = mockState.books.reduce(
        (sum, book) => sum + (book.file_size || 0),
        0
      );
      const diskTotal =
        (mockState.systemStatus as { disk_total_bytes?: number })
          .disk_total_bytes || 500 * 1024 * 1024 * 1024;
      const storagePayload = {
        // The books-library root's host path (root_dir is write-only on /config).
        path: mockState.config.root_dir,
        total_bytes: diskTotal,
        used_bytes: librarySize,
        free_bytes: Math.max(0, diskTotal - librarySize),
        percent_used: diskTotal > 0 ? (librarySize / diskTotal) * 100 : 0,
      };
      return route.fulfill(
        jsonResponse({ ...storagePayload, data: storagePayload })
      );
    }

    // Core's integration instance routes (F7-09): bare bodies, problem+json
    // refusals. ai/openai's api_key is the config fixture's openai_api_key, so
    // GET /config's secret status follows an instance write.
    if (pathname === '/api/core/v1/integrations/adapters' && method === 'GET') {
      return route.fulfill(jsonResponse({ items: [] }));
    }
    const integ = pathname.match(
      /^\/api\/core\/v1\/integrations\/(ai|metadata|download|notify)\/instances(?:\/([^/]+))?(\/hold|\/health|\/test)?$/
    );
    if (integ) {
      const kind = integ[1] as MockIntegrationKind;
      const id = integ[2] ? decodeURIComponent(integ[2]) : undefined;
      const list = mockState.integrations[kind];
      const cfg = mockState.config as unknown as Record<string, unknown>;
      const served = (inst: MockIntegrationInstance) =>
        kind === 'ai' && inst.id === 'openai'
          ? { ...inst, secrets_set: { ...inst.secrets_set, api_key: Boolean(cfg.openai_api_key) } }
          : inst;
      const missing = () =>
        route.fulfill(coreProblem(404, 'not_found', `there is no ${kind}/${id} integration`));
      if (!id) {
        if (method === 'GET') return route.fulfill(jsonResponse({ items: list.map(served) }));
        if (method === 'POST') {
          const body = route.request().postDataJSON() as Record<string, unknown>;
          if (list.some((i) => i.id === body.id)) {
            return route.fulfill(coreProblem(409, 'conflict', `${kind}/${body.id} already exists`));
          }
          const secrets = (body.secrets ?? {}) as Record<string, string>;
          const created: MockIntegrationInstance = {
            kind,
            id: String(body.id),
            adapter: String(body.adapter),
            name: String(body.name ?? body.id),
            enabled: Boolean(body.enabled),
            priority: Number(body.priority ?? 0),
            origin: 'operator',
            local: Boolean(body.local),
            settings: (body.settings ?? {}) as Record<string, unknown>,
            secrets_set: Object.fromEntries(
              Object.entries(secrets).filter(([, v]) => v).map(([k]) => [k, true])
            ),
            limits: (body.limits ?? {}) as Record<string, unknown>,
            version: 1,
            stored: true,
          };
          if (kind === 'ai' && created.id === 'openai' && secrets.api_key) cfg.openai_api_key = secrets.api_key;
          list.push(created);
          return route.fulfill(jsonResponse(served(created), 201));
        }
      }
      const idx = list.findIndex((i) => i.id === id);
      if (integ[3] === '/hold' && method === 'DELETE') {
        return idx < 0 ? missing() : route.fulfill({ status: 204, body: '' });
      }
      if (integ[3] === '/health' && method === 'GET') {
        return idx < 0 ? missing() : route.fulfill(jsonResponse({ status: 'ok' }));
      }
      if (integ[3] === '/test' && method === 'POST') {
        return idx < 0 ? missing() : route.fulfill(jsonResponse({ ok: true }));
      }
      if (!integ[3] && method === 'GET') {
        return idx < 0 ? missing() : route.fulfill(jsonResponse(served(list[idx])));
      }
      if (!integ[3] && method === 'DELETE') {
        if (idx < 0) return missing();
        list.splice(idx, 1);
        return route.fulfill({ status: 204, body: '' });
      }
      if (!integ[3] && method === 'PUT') {
        if (idx < 0) return missing();
        const body = route.request().postDataJSON() as Record<string, unknown>;
        const stored = list[idx];
        if (body.version !== stored.version) {
          return route.fulfill(
            coreProblem(409, 'version_conflict', `${kind}/${id} changed since it was read`)
          );
        }
        const settings: Record<string, unknown> = {};
        const secretsSet = { ...stored.secrets_set };
        for (const [k, v] of Object.entries((body.settings ?? {}) as Record<string, unknown>)) {
          if (v === null) {
            delete secretsSet[k];
            if (kind === 'ai' && id === 'openai' && k === 'api_key') cfg.openai_api_key = '';
          } else {
            settings[k] = v;
          }
        }
        for (const [k, v] of Object.entries((body.secrets ?? {}) as Record<string, string>)) {
          if (!v) continue;
          secretsSet[k] = true;
          if (kind === 'ai' && id === 'openai' && k === 'api_key') cfg.openai_api_key = v;
        }
        list[idx] = {
          ...stored,
          name: String(body.name ?? stored.name),
          enabled: Boolean(body.enabled),
          priority: Number(body.priority ?? stored.priority),
          local: Boolean(body.local),
          settings,
          secrets_set: secretsSet,
          limits: (body.limits ?? {}) as Record<string, unknown>,
          version: stored.version + 1,
        };
        return route.fulfill(jsonResponse(served(list[idx])));
      }
    }

    // Core's library browse route (F7-09): the registered roots without root,
    // the directories under root/rel with it, and with files=true the files
    // too (size and mod_time). A directory carries excluded when it holds the
    // marker, and the listing carries the root's disk figures (readable,
    // writable, total and free bytes; core has no library_bytes). The roots
    // are books-library (the config's root_dir) and import-<n> (the import
    // paths); a directory's children come from the filesystem fixture, keyed by
    // host path.
    if (pathname === '/api/core/v1/library/browse' && method === 'GET') {
      if (typeof mockState.failures.filesystem === 'number') {
        return route.fulfill(
          coreProblem(mockState.failures.filesystem, 'library.not_found', 'Directory does not exist.')
        );
      }
      const roots = [
        { id: 'books-library', name: 'Library', role: 'library', host: String(mockState.config.root_dir) },
        ...mockState.importPaths.map((p) => ({
          id: `import-${p.id}`,
          name: p.path,
          role: 'import',
          host: p.path,
        })),
      ];
      const rootId = url.searchParams.get('root');
      if (!rootId) {
        return route.fulfill(
          jsonResponse({
            roots: roots.map(({ id, name, role }) => ({ id, name, role, path: `${id}:` })),
          })
        );
      }
      const root = roots.find((r) => r.id === rootId);
      if (!root) return route.fulfill(coreProblem(404, 'library.root_not_found', `no root ${rootId}`));
      const rel = url.searchParams.get('rel') || '';
      const host = rel ? `${root.host.replace(/\/+$/, '')}/${rel}` : root.host;
      const stored = (mockState.filesystem as Record<string, MockFilesystemEntry>)[host];
      const files = url.searchParams.get('files') === 'true';
      const entries = (stored?.items ?? [])
        .filter((item) => item.is_dir || files)
        .sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0))
        .map((item) => ({
          name: item.name,
          rel: rel ? `${rel}/${item.name}` : item.name,
          is_dir: item.is_dir,
          ...(item.is_dir && item.excluded ? { excluded: true } : {}),
          ...(!item.is_dir && item.size !== undefined ? { size: item.size } : {}),
          ...(!item.is_dir && item.mod_time !== undefined ? { mod_time: item.mod_time } : {}),
        }));
      const parentRel = rel.includes('/') ? rel.slice(0, rel.lastIndexOf('/')) : '';
      const d = stored?.disk_info;
      return route.fulfill(
        jsonResponse({
          root: rootId,
          rel,
          parent: rel ? { root: rootId, rel: parentRel } : null,
          entries,
          ...(d
            ? {
                disk: {
                  readable: d.readable,
                  writable: d.writable,
                  ...(d.total_bytes !== undefined ? { total_bytes: d.total_bytes } : {}),
                  ...(d.free_bytes !== undefined ? { free_bytes: d.free_bytes } : {}),
                },
              }
            : {}),
        })
      );
    }

    // Config endpoint
    if (pathname === '/api/v1/config') {
      if (method === 'GET') {
        const t = maybeTimeout(mockState.failures.getConfig); if (t) return t;
        const f = maybeFailStatus(mockState.failures.getConfig, 'Failed to fetch config'); if (f) return f;
        return route.fulfill(jsonResponse({ data: configToView(mockState.config) }));
      }
      if (method === 'PUT') {
        const t = maybeTimeout(mockState.failures.updateConfig); if (t) return t;
        const f = maybeFailStatus(mockState.failures.updateConfig, 'Failed to update config'); if (f) return f;
        let body: { set?: Record<string, unknown>; unset?: string[] } | null = null;
        try {
          body = route.request().postDataJSON();
        } catch {
          // ignore parse errors
        }
        if (body && typeof body === 'object') {
          const refused = configUpdateRefusal(body);
          // The server checks a written root_dir (a books-library root) exists;
          // failures.filesystem stands for "that directory does not exist".
          if (
            body.set &&
            'root_dir' in body.set &&
            typeof mockState.failures.filesystem === 'number'
          ) {
            return route.fulfill(
              jsonResponse(
                {
                  error: 'root_dir: must be an absolute path that exists — nothing was saved',
                  code: 'config_invalid',
                  fields: [{ key: 'root_dir', error: 'must be an absolute path that exists' }],
                },
                422
              )
            );
          }
          if (refused) {
            return route.fulfill(jsonResponse({ error: refused.error }, refused.status));
          }
          applyConfigUpdate(mockState.config as unknown as Record<string, unknown>, body);
        }
        return route.fulfill(jsonResponse({ data: configToView(mockState.config) }));
      }
    }

    // Backup endpoints - CRITICAL for backup-restore tests. Core's routes
    // (F8-04a): bare bodies, problem+json errors, create answers 202 with a
    // task id, restore answers 202 with the staged pending restore.
    const backupsPath = '/api/core/v1/backups';
    const backupProblem = (failure: number | string | undefined, detail: string) =>
      typeof failure === 'number' ? route.fulfill(coreProblem(failure, 'internal', detail)) : null;
    if (pathname === backupsPath && method === 'GET') {
      const f = backupProblem(mockState.failures.listBackups, 'Failed to list backups'); if (f) return f;
      return route.fulfill(jsonResponse({ backups: mockState.backups }));
    }

    if (pathname === backupsPath && method === 'POST') {
      const f = backupProblem(mockState.failures.createBackup, 'Failed to create backup'); if (f) return f;
      // The mock finishes the task at once, so the next list shows the archive.
      const created: MockBackup = {
        id: '01JZZZZZZZZZZZZZZZZZZZZZZZ',
        name: `backup-${Date.now()}.tar.zst`,
        size: 25 * 1024 * 1024,
        created_at: new Date().toISOString(),
        format: 'core/1',
        provenance: 'own',
        reason: 'manual',
      };
      mockState.backups.unshift(created);
      return route.fulfill(jsonResponse({ task_id: 'task-backup-1' }, 202));
    }

    const backupRestore = pathname.match(/^\/api\/core\/v1\/backups\/([^/]+)\/restore$/);
    if (backupRestore && method === 'POST') {
      if (typeof mockState.failures.restoreBackup === 'number') {
        return route.fulfill(
          coreProblem(mockState.failures.restoreBackup, 'verify_failed', 'Backup file is corrupt.')
        );
      }
      // The server stages the restore and restarts to apply it (202).
      return route.fulfill(
        jsonResponse(
          {
            pending: {
              archive_id: decodeURIComponent(backupRestore[1]),
              kind: 'archive',
              staged_at: new Date().toISOString(),
              expires_at: new Date(Date.now() + 3600_000).toISOString(),
              warnings: [],
            },
            restart_required: true,
          },
          202
        )
      );
    }

    if (pathname.startsWith(`${backupsPath}/`) && method === 'DELETE') {
      const f = backupProblem(mockState.failures.deleteBackup, 'Failed to delete backup'); if (f) return f;
      const id = decodeURIComponent(pathname.slice(backupsPath.length + 1));
      mockState.backups = mockState.backups.filter((item) => item.id !== id);
      return route.fulfill({ status: 204, body: '' });
    }

    // Import paths
    if (pathname === '/api/v1/import-paths' && method === 'GET') {
      // api.getImportPaths reads `body.data.import_paths` (2026-09-25
      // snake_case naming sweep; the wire key used to be camelCase).
      const importPaths = { import_paths: mockState.importPaths };
      return route.fulfill(
        jsonResponse({ ...importPaths, data: importPaths })
      );
    }

    if (pathname === '/api/v1/import-paths' && method === 'POST') {
      let postedPath = '/unknown';
      try {
        const body = route.request().postDataJSON();
        if (body?.path) postedPath = body.path;
      } catch { /* ignore */ }
      const nextId =
        mockState.importPaths.reduce((max, item) => Math.max(max, item.id), 0) +
        1;
      const newPath = {
        id: nextId,
        path: postedPath,
        book_count: 0,
      };
      mockState.importPaths.push(newPath);
      // api.addImportPath reads `body.data.import_path ?? body.data`.
      return route.fulfill(
        jsonResponse({ ...newPath, data: { import_path: newPath } }, 201)
      );
    }

    // Books endpoints.
    //
    // This handler used to read ONLY offset and limit, silently ignoring
    // search, filters, tags, library_state and sort. That made every
    // search/filter/sort assertion in the suite fail in the most confusing way
    // possible: the request succeeded, the response looked fine, and the page
    // simply showed every book. A filter that is IGNORED is indistinguishable
    // from a filter that matched everything — the same failure mode the real
    // API has (an unrecognised param returns the whole library with HTTP 200),
    // which is tracked separately as the fail-closed work.
    //
    // Param names mirror src/services/api.ts getBooks() exactly; if that
    // function gains a param, add it here or tests will silently over-match.
    if (pathname === '/api/v1/audiobooks' && method === 'GET') {
      const t = maybeTimeout(mockState.failures.getBooks); if (t) return t;
      const f = maybeFailStatus(mockState.failures.getBooks, 'Server error occurred.'); if (f) return f;

      const q = url.searchParams;
      const str = (b: Record<string, unknown>, k: string) => String(b[k] ?? '').toLowerCase();
      let rows = [...(mockState.books as Array<Record<string, unknown>>)];

      const search = (q.get('search') || '').toLowerCase().trim();
      if (search) {
        // Field-scoped syntax ("title:foo") is parsed client-side into the
        // `filters` param, so anything arriving here is free text.
        rows = rows.filter(
          (b) =>
            str(b, 'title').includes(search) ||
            str(b, 'author_name').includes(search) ||
            str(b, 'series_name').includes(search)
        );
      }

      const libraryState = q.get('library_state');
      if (libraryState) rows = rows.filter((b) => str(b, 'library_state') === libraryState.toLowerCase());

      const tag = q.get('tag');
      if (tag) {
        rows = rows.filter((b) => {
          const tags = b.tags;
          return Array.isArray(tags) && tags.map((x) => String(x).toLowerCase()).includes(tag.toLowerCase());
        });
      }

      // `filters` is a JSON array of { field, value, negated } produced by
      // Library.tsx's buildFieldFilters().
      const filtersRaw = q.get('filters');
      if (filtersRaw) {
        try {
          const parsed = JSON.parse(filtersRaw) as Array<{ field: string; value: string; negated?: boolean }>;
          // Library.tsx's buildFieldFilters() emits the FILTER name ('author',
          // 'series'), which is not the book's field name ('author_name',
          // 'series_name'). Without this mapping str(b, 'author') was always ''
          // and every author/series filter returned zero rows — a filter that
          // matches nothing, which reads exactly like a broken page.
          const FIELD_ALIASES: Record<string, string> = {
            author: 'author_name',
            series: 'series_name',
          };
          for (const flt of parsed) {
            const field = FIELD_ALIASES[flt.field] ?? flt.field;
            rows = rows.filter((b) => {
              const hit = str(b, field) === String(flt.value).toLowerCase();
              return flt.negated ? !hit : hit;
            });
          }
        } catch {
          // A malformed filters param is a test bug; failing loudly beats
          // silently returning the whole library.
          return route.fulfill(jsonResponse({ error: 'invalid filters param' }, 400));
        }
      }

      const sortBy = q.get('sort_by');
      if (sortBy) {
        // Same field-name gap as the `filters` param above: SortField.Author is
        // 'author' and SortField.Series is 'series', but the book fields are
        // 'author_name' and 'series_name'. Sorting on a missing key compares ''
        // to '' for every row, which leaves the order untouched — a sort that
        // silently does nothing.
        const SORT_ALIASES: Record<string, string> = {
          author: 'author_name',
          series: 'series_name',
        };
        const key = SORT_ALIASES[sortBy] ?? sortBy;
        const dir = q.get('sort_order') === 'desc' ? -1 : 1;
        rows.sort((a, b) => str(a, key).localeCompare(str(b, key)) * dir);
      }

      const offset = parseInt(q.get('offset') || '0', 10);
      const limit = parseInt(q.get('limit') || '12', 10);
      return route.fulfill(
        jsonResponse({
          items: rows.slice(offset, offset + limit),
          count: rows.length,
          offset,
          limit,
        })
      );
    }

    // Facets for the Library. Two shapes share this path, told apart by the
    // `scoped` param:
    //   scoped=1  -> useScopedTagFacets (Browse-by-Tag): { scoped_tags, scoped_total }
    //   otherwise -> getBookFacets (the filter drawer's genre/language lists,
    //                useLibraryFilters.ts): { genres, languages }
    // Both are answered with empty, successful results. Left unhandled they fell
    // through to the real server (a 401, at a time the test does not control).
    // That matters for the scoped one: the Browse-by-Tag panel shows its loading
    // state until its first answer settles. The panel is always mounted at a
    // fixed height, so the answer no longer moves the grid, but specs that click
    // right after load still call waitForTagPanel() so they do not race it.
    // scoped_total counts the mock books matching library_state only; the
    // search/tag/field filters the real endpoint also applies are not modelled,
    // and nothing asserts on it.
    if (pathname === '/api/v1/audiobooks/facets' && method === 'GET') {
      if (!url.searchParams.get('scoped')) {
        return route.fulfill(jsonResponse({ genres: [], languages: [] }));
      }
      const state = (url.searchParams.get('library_state') || '').toLowerCase();
      const rows = (mockState.books as Array<Record<string, unknown>>).filter(
        (b) => !state || String(b.library_state ?? '').toLowerCase() === state
      );
      return route.fulfill(jsonResponse({ scoped_tags: [], scoped_total: rows.length }));
    }

    if (pathname === '/api/v1/audiobooks/count') {
      return route.fulfill(jsonResponse({ count: mockState.books.length }));
    }

    if (pathname === '/api/v1/audiobooks/soft-deleted' && method === 'GET') {
      const deleted = mockState.books.filter((b: Record<string, unknown>) => b.marked_for_deletion);
      // api.getSoftDeletedBooks reads `body.data.items`.
      const softDeleted = {
        items: deleted,
        count: deleted.length,
        total: deleted.length,
        offset: 0,
        limit: 100,
      };
      return route.fulfill(jsonResponse({ ...softDeleted, data: softDeleted }));
    }

    if (pathname === '/api/v1/audiobooks/search' && method === 'GET') {
      const t = maybeTimeout(mockState.failures.searchBooks); if (t) return t;
      const f = maybeFailStatus(mockState.failures.searchBooks, 'Failed to search books'); if (f) return f;
      const query = (url.searchParams.get('q') || url.searchParams.get('search') || '').toLowerCase();
      const limit = parseInt(url.searchParams.get('limit') || '50', 10);
      const filtered = mockState.books.filter((b: Record<string, unknown>) => {
        const title = String(b.title || '').toLowerCase();
        const author = String(b.author_name || '').toLowerCase();
        const series = String(b.series_name || '').toLowerCase();
        return title.includes(query) || author.includes(query) || series.includes(query);
      });
      return route.fulfill(jsonResponse({
        items: filtered.slice(0, limit),
        total: filtered.length,
      }));
    }

    // Lane-level data for the Duplicates lane of /review. These are NOT
    // optional extras: the lane fetches both on mount, so leaving them
    // unhandled logs an "Unhandled endpoint" warning on every run and can
    // leave the lane without its rail counts.
    if (pathname === '/api/v1/dedup/stats' && method === 'GET') {
      return route.fulfill(jsonResponse({ stats: mockState.dedupStats ?? [] }));
    }
    if (pathname === '/api/v1/dedup/candidates' && method === 'GET') {
      const limit = parseInt(url.searchParams.get('limit') || '50', 10);
      const offset = parseInt(url.searchParams.get('offset') || '0', 10);
      const all = (mockState.dedupCandidates ?? []) as unknown[];
      return route.fulfill(
        jsonResponse({ candidates: all.slice(offset, offset + limit), total: all.length })
      );
    }

    // Author dedup endpoints
    if (pathname === '/api/v1/authors/duplicates' && method === 'GET') {
      const dedup = mockState.authorDedup as { groups: MockAuthorDedupGroup[]; needs_refresh?: boolean };
      return route.fulfill(jsonResponse({ groups: dedup.groups, needs_refresh: dedup.needs_refresh || false }));
    }
    if (pathname === '/api/v1/authors/duplicates/refresh' && method === 'POST') {
      return route.fulfill(jsonResponse({ id: 'dedup-refresh-1', type: 'author-dedup-scan', status: 'running', progress: 0, total: 100, message: 'Starting...' }));
    }
    if (pathname === '/api/v1/authors/merge' && method === 'POST') {
      const body = request.postDataJSON();
      return route.fulfill(jsonResponse({ id: 'merge-op-1', type: 'author-merge', status: 'completed', message: `Merged ${(body?.merge_ids?.length || 0)} authors` }));
    }
    if (pathname.match(/\/api\/v1\/authors\/\d+\/rename/) && method === 'PUT') {
      return route.fulfill(jsonResponse({ message: 'Author renamed' }));
    }
    if (pathname.match(/\/api\/v1\/authors\/\d+\/name/) && method === 'PUT') {
      return route.fulfill(jsonResponse({ message: 'Author renamed' }));
    }
    if (pathname.match(/\/api\/v1\/authors\/\d+\/split/) && method === 'POST') {
      return route.fulfill(jsonResponse({ authors: [{ id: 100, name: 'Author A' }, { id: 101, name: 'Author B' }], books_updated: 3 }));
    }
    if (pathname.match(/\/api\/v1\/authors\/\d+\/resolve-production/) && method === 'POST') {
      return route.fulfill(jsonResponse({
        operation: { id: 'resolve-prod-1', type: 'resolve-production-author', status: 'running', progress: 0, total: 100, message: 'Resolving...' },
      }));
    }
    const reclassifyAs = pathname.match(/\/api\/v1\/authors\/(\d+)\/reclassify-as-narrator/);
    if (reclassifyAs && method === 'POST') {
      // 202 + the queued entities.author-reclassify op, like POST /authors/merge. The
      // lane polls core's GET /tasks/runs/<id>, which answers an undeclared id as a
      // completed op.
      return route.fulfill(jsonResponse({ id: `reclassify-op-${reclassifyAs[1]}`, type: 'entities.author-reclassify', status: 'queued' }, 202));
    }
    if (pathname.match(/\/api\/v1\/operations\/[^/]+\/result/) && method === 'GET') {
      return route.fulfill(jsonResponse({
        result_data: [
          { group_index: 0, action: 'merge', canonical_name: 'Test Author', reason: 'Same author', confidence: 'high' },
        ],
      }));
    }

    // Series dedup endpoints
    if (pathname === '/api/v1/series/duplicates' && method === 'GET') {
      const dedup = mockState.seriesDedup as { groups: MockSeriesDupGroup[]; total_series?: number };
      // Transform MockSeriesDupGroup to the real SeriesDupGroup shape
      const groups = (dedup.groups || []).map((g) => ({
        name: g.canonical.name,
        count: g.book_count,
        series: [
          { id: g.canonical.id, name: g.canonical.name, created_at: new Date().toISOString(), books: (g.books || []) },
          ...g.variants.map((v) => ({ id: v.id, name: v.name, created_at: new Date().toISOString(), books: [] })),
        ],
        suggested_name: g.canonical.name,
        match_type: 'fuzzy',
      }));
      return route.fulfill(jsonResponse({ groups, count: groups.length, total_series: dedup.total_series || 0 }));
    }
    if (pathname === '/api/v1/series/duplicates/refresh' && method === 'POST') {
      return route.fulfill(jsonResponse({ id: 'series-refresh-1', type: 'series-dedup-scan', status: 'running', progress: 0, total: 100, message: 'Starting...' }));
    }
    if (pathname === '/api/v1/series/deduplicate' && method === 'POST') {
      return route.fulfill(jsonResponse({ id: 'series-merge-1', type: 'series-merge', status: 'completed', message: 'Series merged' }));
    }
    if (pathname.match(/\/api\/v1\/series\/\d+\/name/) && method === 'PUT') {
      return route.fulfill(jsonResponse({ message: 'Series renamed' }));
    }

    // Dedup validation
    if (pathname === '/api/v1/dedup/validate' && method === 'POST') {
      const body = request.postDataJSON();
      return route.fulfill(jsonResponse({ results: [{ source: 'openlibrary', title: body?.query || 'Test', author: 'Test Author' }], query: body?.query || '', type: body?.type || 'author' }));
    }

    // System tasks (scheduler)
    if (pathname === '/api/v1/system/tasks' && method === 'GET') {
      return route.fulfill(jsonResponse({ tasks: [
        { name: 'library_scan', description: 'Scan library folders', category: 'library', enabled: true, interval_minutes: 0, run_on_startup: false },
        { name: 'dedup_refresh', description: 'Refresh author & series dedup cache', category: 'maintenance', enabled: true, interval_minutes: 360, run_on_startup: false },
        { name: 'resolve_production_authors', description: 'Resolve real authors for production companies', category: 'maintenance', enabled: false, interval_minutes: 0, run_on_startup: false },
      ] }));
    }
    if (pathname.match(/\/api\/v1\/system\/tasks\/[^/]+\/run/) && method === 'POST') {
      return route.fulfill(jsonResponse({ id: 'task-run-1', type: 'task', status: 'running', progress: 0, total: 100, message: 'Running...' }));
    }

    // Audiobook versions sub-endpoint
    if (pathname.match(/\/api\/v1\/audiobooks\/[^/]+\/versions$/) && method === 'GET') {
      const bookId = pathname.split('/')[4];
      const book = mockState.books.find((b: Record<string, unknown>) => b.id === bookId);
      if (book && book.version_group_id) {
        const versions = mockState.books.filter(
          (b: Record<string, unknown>) => b.version_group_id === book.version_group_id
        );
        // api.getBookVersions reads `body.data.versions`.
        return route.fulfill(jsonResponse({ versions, data: { versions } }));
      }
      return route.fulfill(
        jsonResponse({ versions: [], data: { versions: [] } })
      );
    }

    if (pathname.match(/\/api\/v1\/audiobooks\/[^/]+\/versions$/) && method === 'POST') {
      const bookId = pathname.split('/')[4];
      const body = request.postDataJSON();
      const otherId = body?.other_id;
      const book = mockState.books.find((b: Record<string, unknown>) => b.id === bookId);
      if (book) {
        const groupId = book.version_group_id || `group-${Date.now()}`;
        // Update both books to share group
        mockState.books = mockState.books.map((b: Record<string, unknown>) => {
          if (b.id === bookId) return { ...b, version_group_id: groupId, is_primary_version: b.is_primary_version ?? true };
          if (b.id === otherId) return { ...b, version_group_id: groupId };
          return b;
        }) as typeof mockState.books;
      }
      return route.fulfill(jsonResponse({ message: 'Linked' }));
    }

    // Unlink version (DELETE)
    if (pathname.match(/\/api\/v1\/audiobooks\/[^/]+\/versions$/) && method === 'DELETE') {
      const bookId = pathname.split('/')[4];
      const body = request.postDataJSON();
      const otherId = body?.other_id;
      const book = mockState.books.find((b: Record<string, unknown>) => b.id === bookId);
      if (book && book.version_group_id) {
        const groupId = book.version_group_id;
        // Remove the other book from the group
        mockState.books = mockState.books.map((b: Record<string, unknown>) => {
          if (b.id === otherId) return { ...b, version_group_id: undefined, is_primary_version: false };
          return b;
        }) as typeof mockState.books;
        // If only one book left in group, remove group from it too
        const remaining = mockState.books.filter((b: Record<string, unknown>) => b.version_group_id === groupId);
        if (remaining.length <= 1) {
          mockState.books = mockState.books.map((b: Record<string, unknown>) => {
            if (b.version_group_id === groupId) return { ...b, version_group_id: undefined, is_primary_version: false };
            return b;
          }) as typeof mockState.books;
        }
      }
      return route.fulfill(jsonResponse({ message: 'Unlinked' }));
    }

    // Audiobook tags sub-endpoint
    if (pathname.match(/\/api\/v1\/audiobooks\/[^/]+\/tags$/) && method === 'GET') {
      const bookId = pathname.split('/')[4];
      const book = mockState.books.find((b: Record<string, unknown>) => b.id === bookId);
      return route.fulfill(jsonResponse({
        tags: {},
        media: [],
        media_info: {
          codec: book?.codec || 'M4B',
          bitrate: book?.bitrate || 128,
          sample_rate: book?.sample_rate || 44100,
          channels: 2,
          bit_depth: 16,
        },
        file_count: 1,
        duration: book?.duration || 0,
      }));
    }

    // Set primary version
    if (pathname.match(/\/api\/v1\/audiobooks\/[^/]+\/set-primary$/) && method === 'PUT') {
      const bookId = pathname.split('/')[4];
      const book = mockState.books.find((b: Record<string, unknown>) => b.id === bookId);
      if (book && book.version_group_id) {
        mockState.books = mockState.books.map((b: Record<string, unknown>) => {
          if (b.version_group_id === book.version_group_id) {
            return { ...b, is_primary_version: b.id === bookId };
          }
          return b;
        }) as typeof mockState.books;
      }
      return route.fulfill(jsonResponse({ message: 'Primary set' }));
    }

    // Fetch metadata for specific book
    if (pathname.match(/\/api\/v1\/audiobooks\/[^/]+\/fetch-metadata$/) && method === 'POST') {
      const bookId = pathname.split('/')[4];
      const book = mockState.books.find((b: Record<string, unknown>) => b.id === bookId);
      if (book?.fetch_metadata_error) {
        const delayMs = (book as Record<string, unknown>).fetch_metadata_delay_ms as number || 0;
        if (delayMs > 0) await new Promise(resolve => setTimeout(resolve, delayMs));
        return route.fulfill(jsonResponse({ error: 'Metadata fetch failed' }, 500));
      }
      const delayMs = (book as Record<string, unknown>)?.fetch_metadata_delay_ms as number || 0;
      if (delayMs > 0) await new Promise(resolve => setTimeout(resolve, delayMs));
      if (book) {
        Object.assign(book, {
          publisher: book.publisher || 'Test Publisher',
          description: book.description || 'Updated metadata',
        });
      }
      return route.fulfill(jsonResponse({ message: 'Metadata fetched', book: book || {}, source: 'mock' }));
    }

    // Parse with AI for specific book
    if (pathname.match(/\/api\/v1\/audiobooks\/[^/]+\/parse-with-ai$/) && method === 'POST') {
      const bookId = pathname.split('/')[4];
      const book = mockState.books.find((b: Record<string, unknown>) => b.id === bookId);
      return route.fulfill(jsonResponse({ message: 'Parsed', book: book || {}, confidence: 'high' }));
    }

    // Restore soft-deleted book
    if (pathname.match(/\/api\/v1\/audiobooks\/[^/]+\/restore$/) && method === 'POST') {
      const bookId = pathname.split('/')[4];
      mockState.books = mockState.books.map((b: Record<string, unknown>) =>
        b.id === bookId ? { ...b, marked_for_deletion: false } : b
      ) as typeof mockState.books;
      return route.fulfill(jsonResponse({ message: 'Restored' }));
    }

    // Generic audiobook GET by ID (must come AFTER sub-path handlers)
    // Bare book URL: /api/v1/audiobooks/<id>. api.getBook reads `body.data`, so
    // the response must carry the { data: ... } envelope; the top-level fields
    // are kept for legacy readers.
    if (pathname.match(/\/api\/v1\/audiobooks\/[^/]+$/) && method === 'GET') {
      const bookId = pathname.split('/').pop() || '';
      const book = mockState.books.find((b) => b.id === bookId);
      if (book) {
        return route.fulfill(jsonResponse({ ...book, data: book }));
      }
      return route.fulfill(jsonResponse({ error: 'Not found' }, 404));
    }

    // Operations endpoints
    if (pathname === '/api/v1/operations/active' && method === 'GET') {
      const f = maybeFailStatus(mockState.failures.operationsActive, 'Failed to fetch operations'); if (f) return f;
      const active = (mockState.operations as { active?: unknown[] }).active || [];
      return route.fulfill(jsonResponse({ operations: active }));
    }

    // Operations v2 timeline — the ONLY source useOperationsStore reads for the
    // Activity page's "Active Operations" section. api.getOperationTimeline
    // reads `body.data.operations`.
    if (pathname === `${CORE_TASKS}/timeline` && method === 'GET') {
      const timeline =
        (mockState.operations as { timeline?: Array<Record<string, unknown>> }).timeline || [];
      return route.fulfill(coreTimelineBody(timeline));
    }

    // Clear stale ops: drops every terminal op from the timeline, matching the
    // server behaviour the Activity page's "Clear Stale" button relies on.
    if (pathname === '/api/v1/operations/clear-stale' && method === 'POST') {
      const ops = mockState.operations as { timeline?: Array<Record<string, unknown>> };
      const before = (ops.timeline || []).length;
      // Must match the real terminal set in services/api.ts. 'interrupted_quiesced'
      // was missing here: it is the status three of the four resume policies produce,
      // and it became common once shutdown started recording interrupted runs as
      // resumable rather than as plain cancels.
      const TERMINAL = [
        'completed',
        'failed',
        'canceled',
        'interrupted_dropped',
        'interrupted_restart',
        'interrupted_quiesced',
      ];
      ops.timeline = (ops.timeline || []).filter(
        (op) => !TERMINAL.includes(String(op.status))
      );
      const cleared = before - ops.timeline.length;
      return route.fulfill(jsonResponse({ cleared, data: { cleared } }));
    }

    // Cancel an operation: api.cancelOperation issues core's
    // POST /tasks/runs/<id>/cancel, then the page re-fetches the timeline, so
    // drop the row here. Specs that track no timeline row get the same 200.
    const cancelOp = pathname.match(/^\/api\/core\/v1\/tasks\/runs\/([^/]+)\/cancel$/);
    if (cancelOp && method === 'POST') {
      const opId = decodeURIComponent(cancelOp[1]);
      const ops = mockState.operations as { timeline?: Array<Record<string, unknown>> };
      const row = (ops.timeline || []).find((op) => op.id === opId);
      ops.timeline = (ops.timeline || []).filter((op) => op.id !== opId);
      return route.fulfill(coreRunBody({ ...(row || { id: opId }), id: opId, status: 'canceled' }));
    }

    // Activity feed. fetchActivity reads `body.data.{entries,total}`.
    if (pathname === '/api/v1/activity' && method === 'GET') {
      const all = mockState.activity as Array<Record<string, unknown>>;
      const level = url.searchParams.get('level');
      // Honour tier / exclude_tiers like the real endpoint: the Activity page
      // asks for the feed without digests and for the digests alone
      // (tier=digest), so a mock that ignored them served every row twice.
      const tier = url.searchParams.get('tier');
      const excluded = (url.searchParams.get('exclude_tiers') || '')
        .split(',')
        .filter(Boolean);
      const filtered = all.filter(
        (entry) =>
          (!level || entry.level === level) &&
          (!tier || entry.tier === tier) &&
          !excluded.includes(String(entry.tier ?? ''))
      );
      const limit = parseInt(url.searchParams.get('limit') || '25', 10);
      const offset = parseInt(url.searchParams.get('offset') || '0', 10);
      const payload = {
        entries: filtered.slice(offset, offset + limit),
        total: filtered.length,
      };
      return route.fulfill(jsonResponse({ ...payload, data: payload }));
    }

    if (pathname === '/api/v1/activity/sources' && method === 'GET') {
      const all = mockState.activity as Array<Record<string, unknown>>;
      const counts = new Map<string, number>();
      for (const entry of all) {
        const source = String(entry.source || 'unknown');
        counts.set(source, (counts.get(source) || 0) + 1);
      }
      const payload = {
        sources: [...counts].map(([source, count]) => ({ source, count })),
      };
      return route.fulfill(jsonResponse({ ...payload, data: payload }));
    }

    if (pathname === '/api/v1/operations/history' && method === 'GET') {
      const history = (mockState.operations as { history?: unknown[] }).history || [];
      const offset = parseInt(url.searchParams.get('offset') || '0', 10);
      const limit = parseInt(url.searchParams.get('limit') || '20', 10);
      return route.fulfill(jsonResponse({
        operations: history.slice(offset, offset + limit),
        total: history.length,
      }));
    }

    if (pathname.match(/\/api\/v1\/operations\/[^/]+\/status/) && method === 'GET') {
      const opId = pathname.split('/')[4];
      const active = (mockState.operations as { active?: Array<Record<string, unknown>> }).active || [];
      const history = (mockState.operations as { history?: Array<Record<string, unknown>> }).history || [];
      const op = [...active, ...history].find((o) => o.id === opId);
      if (op) return route.fulfill(jsonResponse(op));
      return route.fulfill(jsonResponse({
        id: opId,
        status: 'completed',
        progress: 100,
        type: 'scan',
      }));
    }

    if (pathname.match(/\/api\/v1\/operations\/[^/]+\/logs/) && method === 'GET') {
      const f = maybeFailStatus(mockState.failures.operationLogs, 'Failed to fetch operation logs'); if (f) return f;
      const opId = pathname.split('/')[4];
      const logs = (mockState.operations as { logs?: Record<string, unknown[]> }).logs || {};
      return route.fulfill(jsonResponse({ logs: logs[opId] || [], items: logs[opId] || [] }));
    }

    // ── Starting an operation ──────────────────────────────────────────────
    // Two spellings reach the same state change. `POST /operations/v2` is the
    // one the app actually uses (`triggerOp`, api.ts:1972); the v1
    // `/operations/{scan,organize}` routes below were retired server-side in
    // 2c8e3b3c and survive here only because a few specs still stub them
    // directly. The bodies are shared rather than copied: a mock where the two
    // diverge lets a spec pass while the feature is broken in the browser.
    const startScanOp = () => ({
      id: 'op-scan-1', status: 'running', type: 'scan', progress: 0,
    });

    /**
     * runOrganizeOp organizes `bookIds` (or the whole library when empty),
     * mutating mockState.books, and returns the resulting operation row plus
     * the HTTP status to answer with.
     *
     * A book carrying `organize_error` aborts the run AT that book and reports
     * partial progress — the rollback spec asserts on that count, so the early
     * return is load-bearing, not defensive.
     */
    const runOrganizeOp = (
      bookIds: string[]
    ): { op: Record<string, unknown>; status: number } => {
      let errorBook: Record<string, unknown> | null = null;
      const rootDir = (mockState.config.root_dir || '/library').replace(/\/+$/, '');
      mockState.books = mockState.books.map((b) => {
        if (bookIds.length === 0 || bookIds.includes(b.id)) {
          if (b.organize_error) {
            errorBook = b as Record<string, unknown>;
            return b;
          }
          const fileName = b.file_path ? b.file_path.split('/').pop() : `${b.id}.m4b`;
          return {
            ...b,
            library_state: 'organized',
            organized_file_hash: `hash-org-${b.id}`,
            file_path: `${rootDir}/${fileName}`,
          };
        }
        return b;
      }) as typeof mockState.books;
      if (errorBook) {
        return {
          status: 200,
          op: {
            id: 'op-org-1', status: 'error', type: 'organize',
            error_message: (errorBook as Record<string, unknown>).organize_error,
            progress: bookIds.indexOf((errorBook as Record<string, unknown>).id as string),
            total: bookIds.length,
          },
        };
      }
      const count = bookIds.length || mockState.books.length;
      return {
        status: 201,
        op: { id: 'op-org-1', status: 'completed', type: 'organize', progress: count, total: count },
      };
    };

    /** Operations minted by POST /operations/v2, so a later GET can find one no fixture declared. */
    const opStore = mockState.operations as {
      active?: Array<Record<string, unknown>>;
      history?: Array<Record<string, unknown>>;
      timeline?: Array<Record<string, unknown>>;
      logs?: Record<string, unknown[]>;
      minted?: Record<string, Record<string, unknown>>;
    };

    if (pathname === '/api/v1/operations/scan' && method === 'POST') {
      const scanOp = startScanOp();
      return route.fulfill(jsonResponse({ ...scanOp, data: scanOp }, 201));
    }

    if (pathname === '/api/v1/operations/organize' && method === 'POST') {
      let body: Record<string, unknown> = {};
      try { body = request.postDataJSON() || {}; } catch { /* ignore */ }
      const bookIds = Array.isArray(body.book_ids) ? body.book_ids as string[] : [];
      const { op, status } = runOrganizeOp(bookIds);
      return route.fulfill(jsonResponse({ ...op, data: op }, status));
    }

    // POST /tasks/definitions/{kind}/runs — core's start, which every start
    // in the SPA goes through (services/coreTasks.startKind). The kind is
    // books.<def id> for a books op; the answer is {id, kind}.
    const startedKind = startedKindOf(pathname);
    if (startedKind && method === 'POST') {
      let body: Record<string, unknown> = {};
      try { body = request.postDataJSON() || {}; } catch { /* ignore */ }
      const defId = defIdOfKind(startedKind);
      const params = (body.params || {}) as Record<string, unknown>;
      let op: Record<string, unknown>;
      if (defId === 'library.organize') {
        const ids = Array.isArray(params.book_ids) ? params.book_ids as string[] : [];
        op = runOrganizeOp(ids).op;
      } else if (defId === 'library.scan') {
        op = startScanOp();
      } else {
        op = {
          id: `op-${defId.replace(/[^a-z0-9]+/gi, '-') || 'generic'}-1`,
          status: 'running',
          type: defId,
          progress: 0,
        };
      }
      op.def_id = defId;
      opStore.minted = { ...(opStore.minted || {}), [String(op.id)]: op };
      return route.fulfill(coreStartedBody(String(op.id), startedKind));
    }

    // GET /tasks/runs/:id and /tasks/runs/:id/log — served from the SAME
    // mockState.operations store the other handlers read, so fixtures in the
    // v1 or v2 row shapes need no change: coreRunFrom translates them.
    const getRun = pathname.match(/^\/api\/core\/v1\/tasks\/runs\/([^/]+)(\/log)?$/);
    if (getRun && method === 'GET') {
      const opId = decodeURIComponent(getRun[1]);
      if (getRun[2]) {
        const f = maybeFailStatus(mockState.failures.operationLogs, 'Failed to fetch operation logs'); if (f) return f;
        const logs = ((opStore.logs || {})[opId] || []) as Array<Record<string, unknown> | string>;
        const lines = logs.map((l) =>
          typeof l === 'string'
            ? { at: new Date().toISOString(), level: 'info', message: l }
            : {
                at: String(l.created_at ?? l.timestamp ?? new Date().toISOString()),
                level: String(l.level ?? 'info'),
                message: String(l.message ?? ''),
              }
        );
        return route.fulfill(jsonResponse({ lines }));
      }
      const declared = [
        ...(opStore.active || []),
        ...(opStore.history || []),
        ...(opStore.timeline || []),
      ].find((o) => o.id === opId);
      // Fixture rows win over minted ones; the synthetic completed op is the
      // last resort for an id no fixture declared.
      const src: Record<string, unknown> = declared
        || (opStore.minted || {})[opId]
        || { id: opId, type: 'scan', status: 'completed', progress: 100, total: 100 };
      return route.fulfill(coreRunBody({ ...src, id: opId }));
    }

    // Dashboard endpoint
    if (pathname === '/api/v1/dashboard') {
      return route.fulfill(jsonResponse({
        library_count: mockState.books.length,
        import_path_count: mockState.importPaths.length,
        recent_operations: [],
        storage: {
          library_size_bytes: mockState.books.reduce((sum: number, b: Record<string, unknown>) => sum + (Number(b.file_size) || 0), 0),
          total_size_bytes: 0,
          disk_free_bytes: 500 * 1024 * 1024 * 1024,
        },
      }));
    }

    // Authors and Series
    if (pathname === '/api/v1/authors' && method === 'GET') {
      const names = [...new Set(mockState.books.map((b: Record<string, unknown>) => b.author_name).filter(Boolean))];
      // api.getAuthors reads `body.data.items || body.data.authors`.
      const authors = { authors: names.map((name, i) => ({ id: `author-${i}`, name })) };
      return route.fulfill(jsonResponse({ ...authors, data: authors }));
    }

    if (pathname === '/api/v1/series' && method === 'GET') {
      const names = [...new Set(mockState.books.map((b: Record<string, unknown>) => b.series_name).filter(Boolean))];
      // api.getSeries reads `body.data.items || body.data.series`.
      const series = { series: names.map((name, i) => ({ id: `series-${i}`, name })) };
      return route.fulfill(jsonResponse({ ...series, data: series }));
    }

    // Filesystem exclusions (books' routes). Browsing is core's library
    // browse route above; /filesystem/home and /filesystem/browse are deleted.
    // excludeFilesystemPath reads `body.data`.
    if (pathname === '/api/v1/filesystem/exclude' && method === 'POST') {
      try {
        const body = route.request().postDataJSON();
        const targetPath = body?.path;
        if (targetPath) {
          // Update excluded flag in all filesystem entries
          for (const entry of Object.values(mockState.filesystem)) {
            const fsEntry = entry as { items?: Array<{ path: string; excluded: boolean }> };
            if (fsEntry.items) {
              for (const item of fsEntry.items) {
                if (item.path === targetPath) {
                  item.excluded = true;
                }
              }
            }
          }
        }
        const excluded = { excluded: true, path: targetPath };
        return route.fulfill(jsonResponse({ ...excluded, data: excluded }));
      } catch { /* ignore */ }
      return route.fulfill(
        jsonResponse({ excluded: true, path: '', data: { excluded: true, path: '' } })
      );
    }

    if (pathname === '/api/v1/filesystem/exclude' && method === 'DELETE') {
      try {
        const body = route.request().postDataJSON();
        const targetPath = body?.path;
        if (targetPath) {
          for (const entry of Object.values(mockState.filesystem)) {
            const fsEntry = entry as { items?: Array<{ path: string; excluded: boolean }> };
            if (fsEntry.items) {
              for (const item of fsEntry.items) {
                if (item.path === targetPath) {
                  item.excluded = false;
                }
              }
            }
          }
        }
        const included = { excluded: false, path: targetPath };
        return route.fulfill(jsonResponse({ ...included, data: included }));
      } catch { /* ignore */ }
      return route.fulfill(
        jsonResponse({ excluded: false, path: '', data: { excluded: false, path: '' } })
      );
    }

    // Blocked hashes
    if (pathname === '/api/v1/blocked-hashes' && method === 'GET') {
      const f = maybeFailStatus(mockState.failures.blockedHashes, 'Failed to load blocked hashes'); if (f) return f;
      return route.fulfill(jsonResponse({
        items: mockState.blockedHashes,
        total: mockState.blockedHashes.length,
      }));
    }

    if (pathname === '/api/v1/blocked-hashes' && method === 'POST') {
      try {
        const body = route.request().postDataJSON();
        if (body?.hash) {
          mockState.blockedHashes.push({
            hash: body.hash,
            reason: body.reason || '',
            created_at: new Date().toISOString(),
          });
        }
      } catch { /* ignore */ }
      return route.fulfill(jsonResponse({ message: 'Added' }, 201));
    }

    if (pathname.startsWith('/api/v1/blocked-hashes/') && method === 'DELETE') {
      const hash = decodeURIComponent(pathname.split('/').pop() || '');
      mockState.blockedHashes = mockState.blockedHashes.filter(
        (h: { hash: string }) => h.hash !== hash
      );
      return route.fulfill(jsonResponse({ message: 'Removed' }));
    }

    // --- Book sub-resource GET fallback --------------------------------------
    // Anything of the shape /api/v1/audiobooks/<id>/<sub> that has no specific
    // handler above. Returning an empty { data: ... } envelope here keeps the
    // Book Detail tabs from crashing on `undefined` and stops these requests
    // from falling through to the real backend.
    const bookSubResource = pathname.match(
      /^\/api\/v1\/audiobooks\/([^/]+)\/([^/]+)$/
    );
    if (bookSubResource && method === 'GET') {
      const sub = bookSubResource[2];
      if (sub === 'files') {
        const payload = { files: [], count: 0 };
        return route.fulfill(jsonResponse({ ...payload, data: payload }));
      }
      if (sub === 'tags-detailed') {
        return route.fulfill(jsonResponse({ tags: [], data: { tags: [] } }));
      }
      if (sub === 'segments' || sub === 'metadata-rejections' || sub === 'activity') {
        return route.fulfill(jsonResponse({ data: [] }));
      }
      return route.fulfill(jsonResponse({ items: [], data: { items: [] } }));
    }

    // Book update/delete
    if (pathname.startsWith('/api/v1/audiobooks/') && method === 'PUT') {
      const bookId = pathname.split('/')[4];
      const book = mockState.books.find((b: Record<string, unknown>) => b.id === bookId);
      if (book) {
        let body: Record<string, unknown> = {};
        try { body = request.postDataJSON() || {}; } catch { /* ignore */ }
        if (book.force_update_required && !body.force_update) {
          return route.fulfill(jsonResponse({ error: 'Conflict' }, 409));
        }
        Object.assign(book, body);
        return route.fulfill(jsonResponse({ ...book, data: book }));
      }
      return route.fulfill(jsonResponse({ error: 'Not found' }, 404));
    }

    if (pathname.startsWith('/api/v1/audiobooks/') && method === 'DELETE') {
      return route.fulfill(jsonResponse({ message: 'Deleted' }));
    }

    // Batch operations. MUST stay above the generic
    // startsWith('/api/v1/audiobooks/') POST handler below — '/audiobooks/batch'
    // matches that prefix too, so this branch was unreachable and every batch
    // update silently returned the generic { message: 'OK' } instead.
    if (pathname === '/api/v1/audiobooks/batch' && method === 'POST') {
      // Echo the real count. This was also hardcoded to 0, so Library's success
      // toast always read "Updated metadata for 0 audiobooks."
      let ids: unknown[] = [];
      try { ids = (request.postDataJSON()?.ids as unknown[]) ?? []; } catch { /* ignore */ }
      return route.fulfill(
        jsonResponse({ message: 'Batch update complete', updated: ids.length, failed: 0 })
      );
    }

    if (pathname.startsWith('/api/v1/audiobooks/') && method === 'POST') {
      // Handle various POST sub-endpoints (fetch-metadata, parse-with-ai, versions, restore)
      return route.fulfill(jsonResponse({ message: 'OK', book: mockState.books[0] || {} }));
    }

    // Metadata endpoints
    if (pathname.startsWith('/api/v1/metadata/')) {
      return route.fulfill(jsonResponse({ message: 'OK' }));
    }

    // AI endpoints
    if (pathname === '/api/v1/ai/test-connection' && method === 'POST') {
      if (mockState.failures.openaiTest) {
        return route.fulfill(jsonResponse({ error: 'Connection failed' }, mockState.failures.openaiTest));
      }
      return route.fulfill(jsonResponse({ success: true, message: 'Connection successful' }));
    }

    // AI backend-mode status/pull-model (TASK-11). Must come before the
    // "/api/v1/ai/" prefix catch-all below, which would otherwise shadow
    // these with a generic { message: 'OK' } response.
    if (pathname === '/api/v1/ai/backends/status' && method === 'GET') {
      return route.fulfill(jsonResponse({ data: mockState.aiBackendsStatus }));
    }

    if (pathname === '/api/v1/ai/backends/pull-model' && method === 'POST') {
      let model = '';
      try {
        const body = route.request().postDataJSON();
        model = (body && body.model) || '';
      } catch {
        // ignore parse errors
      }
      for (const b of mockState.aiBackendsStatus.backends) {
        if (b.embedding_model?.name === model) b.embedding_model = { name: model, pulled: true };
        if (b.llm_model?.name === model) b.llm_model = { name: model, pulled: true };
      }
      return route.fulfill(jsonResponse({ data: { model, pulled: true } }));
    }

    if (pathname.startsWith('/api/v1/ai/')) {
      return route.fulfill(jsonResponse({ message: 'OK' }));
    }

    // iTunes endpoints
    if (pathname === '/api/v1/itunes/validate' && method === 'POST') {
      const body = request.postDataJSON?.() || {};
      const path = body?.library_path || '';
      if (!path || path.includes('nonexistent') || path.includes('invalid')) {
        return route.fulfill(jsonResponse({ error: 'iTunes library file not found' }, 400));
      }
      const itunesValidation = (mockState.itunes as MockITunesState).validation || {
        total_tracks: 120,
        audiobook_tracks: 12,
        files_found: 12,
        files_missing: 0,
        missing_paths: [],
        duplicate_count: 1,
        estimated_import_time: '12 seconds',
      };
      return route.fulfill(jsonResponse(itunesValidation));
    }

    if (pathname === '/api/v1/itunes/import' && method === 'POST') {
      const opId = `op-itunes-${Date.now()}`;
      return route.fulfill(jsonResponse({
        operation_id: opId,
        status: 'queued',
        message: 'iTunes import queued',
      }));
    }

    if (pathname.startsWith('/api/v1/itunes/import-status/') && method === 'GET') {
      const itunesImportStatus = (mockState.itunes as MockITunesState).importStatus || {
        operation_id: 'op-itunes-default',
        status: 'completed',
        progress: 100,
        message: 'Import completed',
        total_books: 12,
        processed: 12,
        imported: 11,
        linked: 0,
        skipped: 1,
        failed: 0,
        errors: [],
      };
      const opId = pathname.split('/').pop() || itunesImportStatus.operation_id;
      return route.fulfill(jsonResponse({ ...itunesImportStatus, operation_id: opId }));
    }

    if (pathname === '/api/v1/itunes/books' && method === 'GET') {
      const count = (mockState.itunes as MockITunesState).linkedBookCount ?? 0;
      return route.fulfill(jsonResponse({ items: [], count }));
    }

    // Version management
    if (pathname.startsWith('/api/v1/version-groups/')) {
      return route.fulfill(jsonResponse({ id: 'vg-1', books: [] }));
    }

    // Works endpoints
    // Exact match for the collection plus a trailing-slash prefix for
    // sub-resources, so a sibling path that merely shares the prefix
    // (`/api/v1/workspaces`, `/api/v1/works-queue`) is not swallowed here.
    if (pathname === '/api/v1/works' || pathname.startsWith('/api/v1/works/')) {
      return route.fulfill(jsonResponse({ works: [], items: [] }));
    }

    // System logs
    if (pathname === '/api/v1/system/logs') {
      return route.fulfill(jsonResponse({ logs: [] }));
    }

    // Import file
    if (pathname === '/api/v1/import/file' && method === 'POST') {
      const t = maybeTimeout(mockState.failures.importFile); if (t) return t;
      const f = maybeFailStatus(mockState.failures.importFile, 'Failed to import file'); if (f) return f;
      return route.fulfill(jsonResponse({ message: 'File imported' }, 201));
    }

    // Open Library endpoints
    if (pathname === '/api/v1/openlibrary/status' && method === 'GET') {
      return route.fulfill(jsonResponse({
        enabled: true,
        downloads: {},
      }));
    }

    if (pathname === '/api/v1/openlibrary/upload' && method === 'POST') {
      return route.fulfill(jsonResponse({
        message: 'dump file uploaded',
        type: 'editions',
        filename: 'test.gz',
        size: 1024,
      }));
    }

    if (pathname === '/api/v1/openlibrary/download' && method === 'POST') {
      return route.fulfill(jsonResponse({ message: 'download started', types: ['editions'] }, 202));
    }

    if (pathname === '/api/v1/openlibrary/import' && method === 'POST') {
      return route.fulfill(jsonResponse({ message: 'import started', types: ['editions'] }, 202));
    }

    if (pathname === '/api/v1/openlibrary/data' && method === 'DELETE') {
      return route.fulfill(jsonResponse({ message: 'data deleted' }));
    }

    // The shell's module manifest (F9-03). The real server answers it only to a
    // signed-in caller, and the mocked session is not one, so the mock serves the
    // books module as the server declares it.
    if (pathname === '/api/core/v1/modules' && method === 'GET') {
      return route.fulfill(jsonResponse(mockServerModules()));
    }

    // Default: pass through to real server (don't 404 - let it fail naturally)
    console.log(`[Mock API] WARNING: Unhandled endpoint ${method} ${pathname}`);
    return route.continue();
  });
}

/**
 * Setup common routes for all tests
 */
export async function setupCommonRoutes(page: Page) {
  await page.route(HEALTH_URL, (route) => {
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'ok' }),
    });
  });

  await page.route('**/api/v1/system/status', (route) => {
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        status: 'ok',
        library: { book_count: 0, folder_count: 1, total_size: 0 },
        import_paths: { book_count: 0, folder_count: 0, total_size: 0 },
        memory: {},
        runtime: {},
        operations: { recent: [] },
      }),
    });
  });
}

/**
 * Wait for toast notification
 */
export async function waitForToast(
  page: Page,
  text: string,
  timeout = 5000
) {
  await page.waitForSelector(`text=${text}`, { timeout });
}

const DEFAULT_METADATA_SOURCES: MockMetadataSource[] = [
  {
    id: 'audible',
    name: 'Audible',
    enabled: true,
    priority: 1,
    requires_auth: false,
    credentials: {},
  },
  {
    id: 'openlibrary',
    name: 'Open Library',
    enabled: true,
    priority: 2,
    requires_auth: true,
    credentials: { apiKey: '' },
  },
];

const DEFAULT_CONFIG: MockConfig = {
  root_dir: '/library',
  database_path: '/data/library.db',
  database_type: 'pebble',
  playlist_dir: '/library/playlists',
  organization_strategy: 'auto',
  scan_on_startup: false,
  auto_organize: true,
  folder_naming_pattern: '{author}/{series}/{title} ({print_year})',
  file_naming_pattern: '{title} - {author} - read by {narrator}',
  create_backups: true,
  enable_disk_quota: false,
  disk_quota_percent: 80,
  enable_user_quotas: false,
  metadata_sources: DEFAULT_METADATA_SOURCES,
  enable_ai_parsing: false,
  openai_api_key: '',
  concurrent_scans: 4,
  purge_soft_deleted_after_days: 30,
  purge_soft_deleted_delete_files: false,
  log_level: 'info',
  supported_extensions: ['.m4b', '.mp3', '.m4a'],
  exclude_patterns: [],
};

const DEFAULT_SYSTEM_STATUS = {
  status: 'ok',
  library_book_count: 0,
  import_book_count: 0,
  total_book_count: 0,
  library_size_bytes: 0,
  import_size_bytes: 0,
  total_size_bytes: 0,
  disk_total_bytes: 500 * 1024 * 1024 * 1024,
  disk_used_bytes: 0,
  disk_free_bytes: 500 * 1024 * 1024 * 1024,
  root_directory: '/library',
  library: {
    book_count: 0,
    folder_count: 1,
    total_size: 0,
    path: '/library',
  },
  import_paths: {
    book_count: 0,
    folder_count: 0,
    total_size: 0,
  },
  memory: {
    alloc_bytes: 0,
    total_alloc_bytes: 0,
    sys_bytes: 0,
    num_gc: 0,
    heap_alloc: 0,
    heap_sys: 0,
  },
  runtime: {
    go_version: 'go1.25',
    num_goroutine: 1,
    num_cpu: 4,
    os: 'linux',
    arch: 'amd64',
  },
  operations: { recent: [] },
};

const buildConfig = (overrides?: Partial<MockConfig>): MockConfig => ({
  ...DEFAULT_CONFIG,
  ...overrides,
  metadata_sources:
    overrides?.metadata_sources ?? DEFAULT_CONFIG.metadata_sources,
  supported_extensions:
    overrides?.supported_extensions ?? DEFAULT_CONFIG.supported_extensions,
  exclude_patterns:
    overrides?.exclude_patterns ?? DEFAULT_CONFIG.exclude_patterns,
});

const buildSystemStatus = (
  overrides?: Record<string, unknown>
): Record<string, unknown> => ({
  ...DEFAULT_SYSTEM_STATUS,
  ...(overrides || {}),
});

/**
 * Auth state for a signed-in admin on a server with authentication ON. Core reports requires_auth
 * and auth_enabled as one fact (auth_disabled), and the default mock state is "auth off": the SPA
 * disables the SEC5-8 actions that core refuses an auth-disabled caller (add import path, restore a
 * backup, ...), as the real server does. A spec that drives one of those actions signs in with this.
 */
export const signedInAdminAuth = (): MockAuthState => ({
  auth_enabled: true,
  has_users: true,
  requires_auth: true,
  bootstrap_ready: false,
  currentUser: {
    id: 'user-admin',
    username: 'admin',
    email: 'admin@example.test',
    roles: ['admin'],
    status: 'active',
    created_at: '2026-11-27T00:00:00Z',
  },
});

const buildAuthState = (
  overrides?: MockAuthState
): ResolvedMockAuthState => {
  // The default world is a set-up server with authentication off. Core reports
  // setup_required whenever no user exists (auth off included), and since F9-03 the
  // shell answers that with its Set up page, so a spec that wants first run asks for
  // has_users: false itself.
  const hasUsers = overrides?.has_users ?? true;
  const authEnabled = overrides?.auth_enabled ?? false;
  const requiresAuth = overrides?.requires_auth ?? (authEnabled && hasUsers);
  const bootstrapReady = overrides?.bootstrap_ready ?? (authEnabled && !hasUsers);
  return {
    auth_enabled: authEnabled,
    has_users: hasUsers,
    requires_auth: requiresAuth,
    bootstrap_ready: bootstrapReady,
    login_username: overrides?.login_username || 'admin',
    login_password: overrides?.login_password || 'password123',
    currentUser: overrides?.currentUser ?? null,
    sessions: overrides?.sessions || [],
  };
};

/**
 * Generate test audiobooks
 */
export function generateTestBooks(count: number) {
  const authors = [
    'Brandon Sanderson',
    'J.R.R. Tolkien',
    'Terry Pratchett',
    'Isaac Asimov',
    'Ursula K. Le Guin',
  ];
  const series = [
    'The Stormlight Archive',
    'The Lord of the Rings',
    'Discworld',
    'Foundation',
    'Earthsea',
  ];
  const languages = ['en', 'es', 'fr'];

  return Array.from({ length: count }, (_, i) => ({
    id: `book-${i + 1}`,
    title: `Test Book ${i + 1}`,
    author_name: authors[i % authors.length],
    series_name: i % 3 === 0 ? series[i % series.length] : null,
    series_position: i % 3 === 0 ? (i % 5) + 1 : null,
    library_state: i % 4 === 0 ? 'import' : 'organized',
    marked_for_deletion: false,
    language: languages[i % languages.length],
    file_path: `/library/book${i + 1}.m4b`,
    file_hash: `hash-${i + 1}`,
    original_file_hash: `hash-orig-${i + 1}`,
    organized_file_hash: i % 4 !== 0 ? `hash-org-${i + 1}` : null,
    created_at: new Date(2024, 0, i + 1).toISOString(),
    updated_at: new Date(2024, 11, i + 1).toISOString(),
    duration: 3600 + (i * 100),
    file_size: 100000000 + (i * 1000000),
  }));
}

/**
 * Generate test audiobook with full metadata
 */
export function generateTestBook(overrides: Record<string, unknown> = {}) {
  return {
    id: 'test-book-1',
    title: 'The Way of Kings',
    author_name: 'Brandon Sanderson',
    narrator: 'Michael Kramer, Kate Reading',
    series_name: 'The Stormlight Archive',
    series_position: 1,
    publisher: 'Tor Books',
    audiobook_release_year: 2010,
    language: 'en',
    isbn: '9780765326355',
    description: 'Epic fantasy novel',
    genre: 'Fantasy',
    library_state: 'organized',
    marked_for_deletion: false,
    file_path:
      '/library/Brandon Sanderson/The Stormlight Archive/' +
      'The Way of Kings.m4b',
    file_hash: 'hash-twok',
    original_file_hash: 'hash-orig-twok',
    organized_file_hash: 'hash-org-twok',
    created_at: '2024-01-01T12:00:00Z',
    updated_at: '2024-12-01T12:00:00Z',
    duration: 45600,
    file_size: 450000000,
    ...overrides,
  };
}

/**
 * Wait until the Library's Browse-by-Tag panel has settled, i.e. its first
 * scoped-facets answer is in. The panel is always mounted at a fixed height, so
 * the layout above the book grid does not change when the answer arrives; this
 * still gates on it so specs that click Select All or a card checkbox right
 * after load do not race the panel's own loading state. Call it after the
 * Library has loaded and before clicking any selection control.
 *
 * Keyed on the panel's `aria-busy`, which is "true" while a facets answer is
 * outstanding and "false" once it has settled, whatever the answer was (tags,
 * the empty message, or an error), so it does not depend on the mock's copy.
 */
export async function waitForTagPanel(page: Page): Promise<void> {
  await expect(page.getByTestId('tag-cloud-panel')).toHaveAttribute('aria-busy', 'false');
}

/**
 * Setup shared mock API responses and state for tests
 */
export async function setupMockApi(
  page: Page,
  options: MockApiOptions = {}
) {
  // New approach: Use the page.route() based mocking for persistence across navigations
  // This replaces the old addInitScript approach
  await skipWelcomeWizard(page);
  await mockEventSource(page);
  await setupMockApiRoutes(page, options);
}

/**
 * Setup library page with mock books
 */
export async function setupLibraryWithBooks(
  page: Page,
  books: ReturnType<typeof generateTestBooks>,
  options: Omit<MockApiOptions, 'books'> = {}
) {
  await setupMockApi(page, { ...options, books });
}

/**
 * The /api/core/v1/modules document for the books module, built from the generated
 * manifest the server declares and the shell package's version (the shell refuses a
 * server whose core version is not compatible with its own).
 */
function mockServerModules() {
  const shellPkg = JSON.parse(
    readFileSync(
      fileURLToPath(new URL('../../../../core/web/packages/shell/package.json', import.meta.url)),
      'utf8'
    )
  ) as { version: string };
  const m = booksManifest;
  return {
    core: { version: shellPkg.version },
    app: { id: SHELL_APP_ID, display_name: 'Audiobook Organizer', version: '0.0.0', ui_build_id: '' },
    restart_required: false,
    modules: [
      {
        id: m.id,
        version: m.version,
        display_name: m.displayName,
        ui: {
          pages: [...m.pages],
          nav: [...m.nav],
          settings_panels: [...m.settingsPanels],
          widgets: [...m.widgets],
          banners: [...m.banners],
          top_bar_items: [...m.topBarItems],
          user_page: [...m.userPage],
          activity_panes: [...m.activityPanes],
          setup_steps: [...m.setupSteps],
        },
      },
    ],
  };
}
