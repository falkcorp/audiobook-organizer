// file: web/src/services/api.throttleReset.test.ts
// version: 2.0.0
// guid: c41d7e08-95b3-4a6f-8e2d-6f0a3b9c7d15
// last-edited: 2026-12-06

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { getProviderThrottles, startThrottleReset } from './api';
import { coreRunResponse, requestJson, requestUrl } from '../test/coreRuns';

const mockFetch = vi.fn();

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

async function postedBody(): Promise<Record<string, unknown>> {
  return (await requestJson(mockFetch.mock.calls[0]![0])) as Record<string, unknown>;
}

const started = () => {
  const r = coreRunResponse('op-9', 'queued', { kind: 'core.integrations.release-holds' });
  return new Response(r.body, { status: 202, headers: r.headers });
};

describe('throttle reset client', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });
  afterEach(() => {
    mockFetch.mockReset();
  });

  it('startThrottleReset starts core.integrations.release-holds live, with the provider', async () => {
    mockFetch.mockResolvedValueOnce(started());
    const res = await startThrottleReset('audible');
    expect(res.operation_id).toBe('op-9');
    expect(new URL(requestUrl(mockFetch.mock.calls[0]![0])).pathname).toBe(
      '/api/core/v1/tasks/definitions/core.integrations.release-holds/runs'
    );
    expect(await postedBody()).toEqual({ mode: 'live', params: { provider: 'audible' } });
  });

  it('startThrottleReset with no provider sends no params, still live', async () => {
    mockFetch.mockResolvedValueOnce(started());
    await startThrottleReset();
    expect(await postedBody()).toEqual({ mode: 'live' });
  });

  it('getProviderThrottles unwraps the throttles list', async () => {
    mockFetch.mockResolvedValueOnce(
      json({ data: { count: 1, throttles: [{ provider_id: 'audible', seconds_remaining: 5 }] } })
    );
    const list = await getProviderThrottles();
    expect(list).toHaveLength(1);
    expect(list[0].provider_id).toBe('audible');
  });
});
