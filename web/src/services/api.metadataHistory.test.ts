// file: web/src/services/api.metadataHistory.test.ts
// guid: caabc1fb-95f5-4670-ae79-c3a1fb95c101

import { afterEach, describe, expect, it, vi } from 'vitest';
import { getBookMetadataHistory, undoMetadataChange } from './api';

const answer = (body: unknown) =>
  vi.stubGlobal(
    'fetch',
    vi.fn(
      async () =>
        new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } })
    )
  );

describe('book edit history', () => {
  afterEach(() => vi.unstubAllGlobals());

  // The route answers {data: {items}}. Reading a "history" key showed every book as unedited.
  it('reads the rows out of the envelope', async () => {
    answer({ data: { items: [{ id: 1, field: 'title' }], count: 1 } });
    expect(await getBookMetadataHistory('b1')).toHaveLength(1);
  });

  it('reads the undo message out of the envelope', async () => {
    answer({ data: { message: 'undo applied' } });
    expect((await undoMetadataChange('b1', 'title')).message).toBe('undo applied');
  });
});
