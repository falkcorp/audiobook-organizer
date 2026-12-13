// file: web/src/services/coreIntegrations/client.ts
// guid: 5d2f8a61-0c47-4b9e-a3d1-7e6b4c9f2a80

// The SPA's client for core's integration instance routes
// (/api/core/v1/integrations/..., F7-09). Since the integrations flip these own
// what HEAD kept in GET/PUT /api/v1/config and /api/v1/plugins:
//  - metadata sources (metadata/<source id>), their API keys included;
//  - the Deluge Web UI URL and password (download/deluge);
//  - the OpenAI key (ai/openai, field api_key);
//  - webhooks and the e-mail sender (notify/webhook-<n>, notify/email).
// PUT /api/v1/config refuses every credential an instance owns (ruling R12), so
// a credential is written ONLY through the instance PUT here.
//
// Rules this file enforces, each with a test in client.test.ts:
//  - PUT replaces every editable field and carries the stored version, so a change
//    is always read-modify-write over the instance as GET answered it
//    (updateInstance). A body never carries a key the server does not accept.
//  - Secrets are write-only: a secret goes in `secrets` only when there is a value
//    to store; an omitted secret keeps the stored one; a clear is
//    settings.<field> = null. An empty string is never sent as a secret.
//  - A refusal becomes an ApiError with the server's detail (or the first field
//    message), its status and the Problem; nothing is retried.

import {
  createCoreClient,
  readPageBuildId,
  type CoreClient,
  type Problem,
  type components,
} from '@mediacore/api-client';
import { ApiError } from '../apiError';

export type IntegrationKind = 'ai' | 'metadata' | 'download' | 'notify' | 'mediaserver' | string;
export type IntegrationInstance = components['schemas']['core.IntegrationInstance'] & {
  /** The stored row's version; PUT must carry it back. */
  version?: number;
  /** Fields an operator layer locks, by field name: what locks it. */
  locked?: Record<string, string>;
  stored?: boolean;
  updated?: string;
};
export type IntegrationLimits = NonNullable<IntegrationInstance['limits']>;
export type IntegrationHealth = components['schemas']['core.IntegrationHealth'];
export type IntegrationTestResult = components['schemas']['core.IntegrationTestResult'];
export type IntegrationAdapter = NonNullable<
  components['schemas']['core.Page_IntegrationAdapter']['items']
>[number];

/** The editable part of an instance, as POST and the test routes take it. */
export interface IntegrationInstanceBody {
  id?: string;
  adapter?: string;
  name: string;
  enabled?: boolean;
  priority: number;
  local: boolean;
  settings?: Record<string, unknown>;
  secrets?: Record<string, string>;
  limits?: IntegrationLimits | null;
}

/** A change to one stored instance: what to set, which secrets to store, which to clear. */
export interface InstanceChange {
  name?: string;
  enabled?: boolean;
  priority?: number;
  /** Settings to set (merged over the stored ones). */
  settings?: Record<string, unknown>;
  /** Secret fields to store. An empty value is skipped: blank means "leave it". */
  secrets?: Record<string, string>;
  /** Secret fields to clear. */
  clearSecrets?: string[];
}

export const INTEGRATIONS_PATH = '/api/core/v1/integrations';

let client: CoreClient | undefined;

function core(): CoreClient {
  client ??= createCoreClient({ buildId: readPageBuildId(), shell: false });
  return client;
}

/** Drops the cached client; tests only. */
export function resetCoreIntegrationsClientForTest(): void {
  client = undefined;
}

interface Settled {
  data?: unknown;
  error?: Problem;
  response: Response;
}

function problemMessage(problem: Problem | undefined, fallback: string): string {
  const field = problem?.errors?.find((e) => e.message?.trim());
  const fieldText = field ? `${field.field ? `${field.field}: ` : ''}${field.message.trim()}` : '';
  return problem?.detail?.trim() || fieldText || problem?.title?.trim() || fallback;
}

async function settle<T>(p: Promise<unknown>, fallback: string): Promise<T> {
  const { data, error, response } = (await p) as Settled;
  if (!response.ok) {
    throw new ApiError(`${fallback}: ${problemMessage(error, `HTTP ${response.status}`)}`, response.status, error);
  }
  return data as T;
}

// The generated PUT body type makes the read-only members optional but its
// pointer fields required; a body built here is passed untyped.
const anyBody = (b: unknown) => b as never;

const ref = (kind: string, id: string) => ({ params: { path: { kind, id } } });

/** Every instance of kind (one page of up to 500: no kind has that many). */
export async function listInstances(
  kind: IntegrationKind,
  opts: { signal?: AbortSignal } = {}
): Promise<IntegrationInstance[]> {
  const page = await settle<{ items?: IntegrationInstance[] | null }>(
    core().GET('/api/core/v1/integrations/{kind}/instances', {
      params: { path: { kind }, query: { limit: 500 } },
      signal: opts.signal,
    } as never),
    `Failed to list the ${kind} integrations`
  );
  return page?.items ?? [];
}

/** The adapters of kind, with each one's settings schema. */
export async function listAdapters(kind?: IntegrationKind): Promise<IntegrationAdapter[]> {
  const page = await settle<{ items?: IntegrationAdapter[] | null }>(
    core().GET('/api/core/v1/integrations/adapters', {
      params: { query: kind ? { kind } : {} },
    } as never),
    'Failed to list the integration adapters'
  );
  return page?.items ?? [];
}

/** One instance; null when there is none (404). */
export async function getInstance(
  kind: IntegrationKind,
  id: string,
  opts: { signal?: AbortSignal } = {}
): Promise<IntegrationInstance | null> {
  try {
    return await settle<IntegrationInstance>(
      core().GET('/api/core/v1/integrations/{kind}/instances/{id}', {
        ...ref(kind, id),
        signal: opts.signal,
      } as never),
      `Failed to read the ${kind}/${id} integration`
    );
  } catch (e) {
    if (e instanceof ApiError && e.status === 404) return null;
    throw e;
  }
}

/** Creates an instance. Secrets with an empty value are left out. */
export async function createInstance(
  kind: IntegrationKind,
  body: IntegrationInstanceBody
): Promise<IntegrationInstance> {
  const secrets = nonEmpty(body.secrets);
  const out: Record<string, unknown> = {
    id: body.id,
    adapter: body.adapter,
    name: body.name,
    enabled: body.enabled ?? true,
    priority: body.priority,
    local: body.local,
  };
  if (body.settings && Object.keys(body.settings).length > 0) out.settings = body.settings;
  if (secrets) out.secrets = secrets;
  if (body.limits) out.limits = body.limits;
  return settle<IntegrationInstance>(
    core().POST('/api/core/v1/integrations/{kind}/instances', {
      params: { path: { kind } },
      body: anyBody(out),
    } as never),
    `Failed to create the ${kind}/${body.id ?? ''} integration`
  );
}

/**
 * The PUT body for stored with change applied: every editable field (name,
 * enabled, priority, local, limits; {} limits inherit), the merged settings with
 * each cleared secret as null, the typed secrets, and the stored version.
 */
export function replaceBody(stored: IntegrationInstance, change: InstanceChange): Record<string, unknown> {
  const settings: Record<string, unknown> = { ...(stored.settings ?? {}), ...(change.settings ?? {}) };
  for (const field of change.clearSecrets ?? []) settings[field] = null;
  const body: Record<string, unknown> = {
    id: stored.id,
    adapter: stored.adapter,
    name: change.name ?? stored.name,
    enabled: change.enabled ?? stored.enabled,
    priority: change.priority ?? stored.priority,
    local: stored.local,
    settings,
    limits: stored.limits ?? {},
    version: stored.version,
  };
  const secrets = nonEmpty(change.secrets);
  if (secrets) {
    for (const field of Object.keys(secrets)) {
      // A field both typed and cleared is a store: the typed value wins.
      if (settings[field] === null) delete settings[field];
    }
    body.secrets = secrets;
  }
  return body;
}

/** PUT over the stored instance as GET answers it (read-modify-write). */
export async function putInstance(
  stored: IntegrationInstance,
  change: InstanceChange
): Promise<IntegrationInstance> {
  return settle<IntegrationInstance>(
    core().PUT('/api/core/v1/integrations/{kind}/instances/{id}', {
      ...ref(stored.kind, stored.id),
      body: anyBody(replaceBody(stored, change)),
    } as never),
    `Failed to save the ${stored.kind}/${stored.id} integration`
  );
}

/**
 * Reads kind/id and PUTs change over it. Throws an ApiError 404 when there is no
 * such instance: a credential needs an instance to hold it.
 */
export async function updateInstance(
  kind: IntegrationKind,
  id: string,
  change: InstanceChange
): Promise<IntegrationInstance> {
  const stored = await getInstance(kind, id);
  if (!stored) {
    throw new ApiError(
      `There is no ${kind}/${id} integration to save to: add it under Settings > Integrations first`,
      404
    );
  }
  return putInstance(stored, change);
}

/** Stores one secret field of kind/id. */
export function setInstanceSecret(
  kind: IntegrationKind,
  id: string,
  field: string,
  value: string
): Promise<IntegrationInstance> {
  return updateInstance(kind, id, { secrets: { [field]: value } });
}

/** Clears one secret field of kind/id. */
export function clearInstanceSecret(
  kind: IntegrationKind,
  id: string,
  field: string
): Promise<IntegrationInstance> {
  return updateInstance(kind, id, { clearSecrets: [field] });
}

/** Deletes an instance and its secrets. */
export async function deleteInstance(kind: IntegrationKind, id: string): Promise<void> {
  await settle<unknown>(
    core().DELETE('/api/core/v1/integrations/{kind}/instances/{id}', ref(kind, id) as never),
    `Failed to delete the ${kind}/${id} integration`
  );
}

/** Releases the instance's active hold; 204 whether one was active or not. */
export async function releaseHold(kind: IntegrationKind, id: string): Promise<void> {
  await settle<unknown>(
    core().DELETE('/api/core/v1/integrations/{kind}/instances/{id}/hold', ref(kind, id) as never),
    `Failed to release the hold on ${kind}/${id}`
  );
}

/** Probes a stored instance. */
export async function getHealth(kind: IntegrationKind, id: string): Promise<IntegrationHealth> {
  return settle<IntegrationHealth>(
    core().GET('/api/core/v1/integrations/{kind}/instances/{id}/health', ref(kind, id) as never),
    `Failed to check ${kind}/${id}`
  );
}

function nonEmpty(m: Record<string, string> | undefined): Record<string, string> | undefined {
  if (!m) return undefined;
  const out = Object.fromEntries(Object.entries(m).filter(([, v]) => typeof v === 'string' && v !== ''));
  return Object.keys(out).length > 0 ? out : undefined;
}
