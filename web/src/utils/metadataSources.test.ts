// file: web/src/utils/metadataSources.test.ts
// guid: 3d8b5f27-6a41-4e90-b2c8-7f1a9d4e0c53

import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  credentialField,
  defaultMetadataSources,
  hasSavedCredential,
  saveMetadataSources,
  sourceChange,
  uiSourcesFromInstances,
} from './metadataSources';
import {
  resetCoreIntegrationsClientForTest,
  type IntegrationInstance,
} from '../services/coreIntegrations';
import { coreJson, coreProblem, stubCoreFetch } from '../test/coreFetch';

const inst = (id: string, over: Partial<IntegrationInstance> = {}): IntegrationInstance => ({
  kind: 'metadata',
  id,
  adapter: `books.${id}`,
  name: id,
  enabled: true,
  priority: 1,
  origin: 'stored',
  local: false,
  settings: {},
  secrets_set: {},
  limits: {},
  version: 2,
  stored: true,
  ...over,
});

afterEach(() => {
  vi.unstubAllGlobals();
  resetCoreIntegrationsClientForTest();
});

describe('uiSourcesFromInstances', () => {
  it('starts from the defaults when there is no instance', () => {
    expect(uiSourcesFromInstances(undefined).map((s) => s.id)).toEqual([
      'audible',
      'openlibrary',
      'audnexus',
      'google-books',
      'hardcover',
    ]);
    expect(uiSourcesFromInstances([])).toEqual(defaultMetadataSources());
  });

  it('orders by priority and reads a saved key from secrets_set, holding no value', () => {
    const list = uiSourcesFromInstances([
      inst('hardcover', { priority: 3, secrets_set: { api_token: true } }),
      inst('google-books', { priority: 1, secrets_set: { api_key: false } }),
    ]);
    expect(list.map((s) => s.id)).toEqual(['google-books', 'hardcover']);
    expect(hasSavedCredential(list[1], 'apiKey')).toBe(true);
    expect(hasSavedCredential(list[0], 'apiKey')).toBe(false);
    expect(list[1].credentials).toEqual({});
    expect(list.every((s) => s.requiresAuth)).toBe(true);
  });

  it('maps the page key to the adapter field', () => {
    expect(credentialField('hardcover')).toBe('api_token');
    expect(credentialField('google-books')).toBe('api_key');
  });
});

describe('sourceChange', () => {
  it('is null for an untouched stored source', () => {
    expect(sourceChange(uiSourcesFromInstances([inst('audible')])[0])).toBeNull();
  });

  it('names only what moved, a typed key as its field, a clear as clearSecrets', () => {
    const [s] = uiSourcesFromInstances([inst('hardcover', { secrets_set: { api_token: true } })]);
    expect(sourceChange({ ...s, enabled: false, credentials: { apiKey: 'tok' } })).toEqual({
      enabled: false,
      secrets: { api_token: 'tok' },
    });
    expect(sourceChange({ ...s, clearCredentials: ['apiKey'] })).toEqual({
      clearSecrets: ['api_token'],
    });
  });
});

describe('saveMetadataSources', () => {
  it('PUTs a changed source, POSTs a missing one, skips an unchanged one, and reports a refusal', async () => {
    const { calls } = stubCoreFetch({
      'PUT /integrations/metadata/instances/google-books': (c) =>
        coreJson({
          ...inst('google-books'),
          ...(c.body as object),
          secrets_set: { api_key: true },
          version: 3,
        }),
      'POST /integrations/metadata/instances': coreProblem(409, 'conflict', 'already exists'),
    });
    const [audible, google] = uiSourcesFromInstances([
      inst('audible'),
      inst('google-books', { priority: 2 }),
    ]);
    const fresh = defaultMetadataSources().find((s) => s.id === 'hardcover')!;
    const res = await saveMetadataSources([
      audible,
      { ...google, credentials: { apiKey: 'gk' } },
      fresh,
    ]);
    expect(calls.map((c) => `${c.method} ${c.path}`)).toEqual([
      'PUT /integrations/metadata/instances/google-books',
      'POST /integrations/metadata/instances',
    ]);
    expect(calls[0].body).toMatchObject({ version: 2, secrets: { api_key: 'gk' } });
    expect(calls[1].body).toMatchObject({
      id: 'hardcover',
      adapter: 'books.hardcover',
      enabled: false,
    });
    expect(res.failures).toEqual([
      { id: 'hardcover', message: expect.stringContaining('already exists') },
    ]);
    expect(hasSavedCredential(res.sources[1], 'apiKey')).toBe(true);
    expect(res.sources[1].credentials).toEqual({});
  });
});
