// file: web/src/services/coreIntegrations/client.test.ts
// guid: 01219034-987c-4032-9016-a305b03889df

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  clearInstanceSecret,
  createInstance,
  getInstance,
  listInstances,
  releaseHold,
  replaceBody,
  resetCoreIntegrationsClientForTest,
  setInstanceSecret,
  updateInstance,
  type IntegrationInstance,
} from './client';
import { ApiError } from '../apiError';
import { requestJson, requestMethod, requestUrl } from '../../test/coreRuns';

const mockFetch = vi.fn();

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': status >= 400 ? 'application/problem+json' : 'application/json' },
  });
}

const stored = (over: Partial<IntegrationInstance> = {}): IntegrationInstance => ({
  kind: 'ai',
  id: 'openai',
  adapter: 'core.openai_compat',
  name: 'OpenAI',
  enabled: true,
  priority: 20,
  origin: 'stored',
  local: false,
  settings: { url: 'https://api.openai.com/v1', concurrency: 4 },
  secrets_set: { api_key: false },
  limits: {},
  version: 3,
  stored: true,
  ...over,
});

const call = (i: number) => mockFetch.mock.calls[i]!;
const path = (i: number) => new URL(requestUrl(call(i)[0])).pathname;
const method = (i: number) => requestMethod(call(i)[0], call(i)[1]);
const body = (i: number) => requestJson(call(i)[0], call(i)[1]) as Promise<Record<string, unknown>>;

describe('core integrations client', () => {
  beforeEach(() => {
    resetCoreIntegrationsClientForTest();
    global.fetch = mockFetch as unknown as typeof fetch;
  });
  afterEach(() => mockFetch.mockReset());

  it('listInstances reads the kind and unwraps items', async () => {
    mockFetch.mockResolvedValueOnce(json({ items: [stored()], count: 1, limit: 500, offset: 0, total: 1 }));
    const list = await listInstances('ai');
    expect(path(0)).toBe('/api/core/v1/integrations/ai/instances');
    expect(list.map((i) => i.id)).toEqual(['openai']);
  });

  it('getInstance answers null for a 404', async () => {
    mockFetch.mockResolvedValueOnce(
      json({ type: 'about:blank', title: 'Not Found', status: 404, code: 'not_found', request_id: 'r' }, 404)
    );
    expect(await getInstance('download', 'deluge')).toBeNull();
  });

  it('setInstanceSecret reads, then PUTs the whole instance with the version and only the secret', async () => {
    mockFetch.mockResolvedValueOnce(json(stored())).mockResolvedValueOnce(json(stored({ version: 4 })));
    await setInstanceSecret('ai', 'openai', 'api_key', 'sk-new');
    expect(method(1)).toBe('PUT');
    expect(path(1)).toBe('/api/core/v1/integrations/ai/instances/openai');
    expect(await body(1)).toEqual({
      id: 'openai',
      adapter: 'core.openai_compat',
      name: 'OpenAI',
      enabled: true,
      priority: 20,
      local: false,
      settings: { url: 'https://api.openai.com/v1', concurrency: 4 },
      limits: {},
      version: 3,
      secrets: { api_key: 'sk-new' },
    });
  });

  it('clearInstanceSecret sends settings.<field> = null and no secrets', async () => {
    mockFetch.mockResolvedValueOnce(json(stored())).mockResolvedValueOnce(json(stored()));
    await clearInstanceSecret('ai', 'openai', 'api_key');
    const b = await body(1);
    expect((b.settings as Record<string, unknown>).api_key).toBeNull();
    expect(b).not.toHaveProperty('secrets');
  });

  it('never sends an empty secret', () => {
    const b = replaceBody(stored(), { secrets: { api_key: '' } });
    expect(b).not.toHaveProperty('secrets');
  });

  it('updateInstance with no instance is a 404 ApiError and no PUT', async () => {
    mockFetch.mockResolvedValueOnce(
      json({ type: 'about:blank', title: 'Not Found', status: 404, code: 'not_found', request_id: 'r' }, 404)
    );
    await expect(updateInstance('download', 'deluge', { settings: { url: 'http://x' } })).rejects.toMatchObject({
      status: 404,
    });
    expect(mockFetch).toHaveBeenCalledTimes(1);
  });

  it('a refusal carries the server detail and status', async () => {
    mockFetch.mockResolvedValueOnce(json(stored())).mockResolvedValueOnce(
      json(
        {
          type: 'about:blank',
          title: 'Unprocessable',
          status: 422,
          code: 'invalid',
          request_id: 'r',
          errors: [{ field: '/body/settings/url', code: 'invalid', message: 'must be a URL' }],
        },
        422
      )
    );
    const err = await updateInstance('ai', 'openai', { settings: { url: 'x' } }).catch((e) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err.status).toBe(422);
    expect(err.message).toContain('must be a URL');
  });

  it('createInstance POSTs the body without empty secrets', async () => {
    mockFetch.mockResolvedValueOnce(json(stored(), 201));
    await createInstance('metadata', {
      id: 'audible',
      adapter: 'books.audible',
      name: 'Audible',
      enabled: true,
      priority: 1,
      local: false,
      secrets: { api_key: '' },
    });
    expect(method(0)).toBe('POST');
    expect(path(0)).toBe('/api/core/v1/integrations/metadata/instances');
    expect(await body(0)).toEqual({
      id: 'audible',
      adapter: 'books.audible',
      name: 'Audible',
      enabled: true,
      priority: 1,
      local: false,
    });
  });

  it('releaseHold DELETEs the hold route', async () => {
    mockFetch.mockResolvedValueOnce(new Response(null, { status: 204 }));
    await releaseHold('metadata', 'audible');
    expect(method(0)).toBe('DELETE');
    expect(path(0)).toBe('/api/core/v1/integrations/metadata/instances/audible/hold');
  });
});
