// file: web/src/services/api.pendingScans.test.ts
// guid: 9aab8611-19cb-4f41-b456-040d9a7db609

import { afterEach, describe, expect, it, vi } from 'vitest';
import { listPendingScans } from './api';

afterEach(() => {
  vi.unstubAllGlobals();
});

function stubBody(body: unknown) {
  vi.stubGlobal(
    'fetch',
    vi.fn(
      async () =>
        new Response(JSON.stringify(body), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
    )
  );
}

describe('listPendingScans', () => {
  it('returns a pending page', async () => {
    stubBody({ total: 2, total_files: 5, next: '', items: [] });
    await expect(listPendingScans()).resolves.toEqual({
      total: 2,
      total_files: 5,
      next: '',
      items: [],
    });
  });

  it('rejects a body that is not a pending page', async () => {
    stubBody({ data: { books: [] } });
    await expect(listPendingScans()).rejects.toThrow('Could not load pending folders.');
    stubBody(null);
    await expect(listPendingScans()).rejects.toThrow('Could not load pending folders.');
  });
});
