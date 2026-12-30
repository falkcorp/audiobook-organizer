// file: web/src/services/api.duplicateScans.test.ts
// guid: 2cdee38a-fad3-4ea2-a726-18a6c5a38d9e

// The duplicate scans called routes that no longer exist. They are maintenance
// jobs: start one, wait for it, read the result it stored.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { findMetadataHashDuplicates, scanDuplicateFiles } from './api';
import { coreRunResponse } from '../test/coreRuns';

const mockFetch = vi.fn();

function serve(status: string, result: unknown) {
  mockFetch.mockImplementation(async (input: string | Request, init?: RequestInit) => {
    const url = input instanceof Request ? input.url : input;
    const json = (body: unknown, code = 200) =>
      new Response(JSON.stringify(body), {
        status: code,
        headers: { 'Content-Type': 'application/json' },
      });
    if (init?.method === 'POST') return json({ data: { operation_id: 'op1' } }, 202);
    if (url.endsWith('/operations/op1/result')) return json({ data: { result_data: result } });
    return coreRunResponse('op1', status, { reason: 'the disk went away' });
  });
}

describe('duplicate scans', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });
  afterEach(() => mockFetch.mockReset());

  it.each([
    ['scan-duplicate-files', scanDuplicateFiles],
    ['scan-metadata-hash-dups', findMetadataHashDuplicates],
  ] as const)('%s returns the result the job stored', async (jobId, scan) => {
    const stored = { groups: [], total_groups: 0 };
    serve('completed', stored);
    expect(await scan()).toEqual(stored);
    expect(String(mockFetch.mock.calls[0][0])).toContain(`/maintenance/jobs/${jobId}`);
  });

  it('a failed job is an error, not an empty result', async () => {
    serve('failed', null);
    await expect(scanDuplicateFiles()).rejects.toThrow('the disk went away');
  });

  it('a job that stored nothing is an error', async () => {
    serve('completed', null);
    await expect(scanDuplicateFiles()).rejects.toThrow('without a result');
  });
});
