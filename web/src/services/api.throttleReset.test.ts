// file: web/src/services/api.throttleReset.test.ts
// guid: c41d7e08-95b3-4a6f-8e2d-6f0a3b9c7d15

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { getProviderThrottles, releaseProviderHold } from './api';
import { requestMethod, requestUrl } from '../test/coreRuns';

const mockFetch = vi.fn();

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('throttle reset client', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });
  afterEach(() => {
    mockFetch.mockReset();
  });

  it('releaseProviderHold DELETEs the metadata instance hold', async () => {
    mockFetch.mockResolvedValueOnce(new Response(null, { status: 204 }));
    await releaseProviderHold('audible');
    const req = mockFetch.mock.calls[0]![0];
    expect(requestMethod(req, mockFetch.mock.calls[0]![1])).toBe('DELETE');
    expect(new URL(requestUrl(req)).pathname).toBe(
      '/api/core/v1/integrations/metadata/instances/audible/hold'
    );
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
