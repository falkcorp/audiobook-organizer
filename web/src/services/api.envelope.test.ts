// file: web/src/services/api.envelope.test.ts
// guid: d5de44c1-422d-4989-bfa4-c63b6bfbcf4b

// Most handlers answer {"data": …}. A client function that returned the parsed body
// as-is compiled (the body is `any`) and gave its caller an object whose every field
// was undefined: saved columns and filter presets never loaded, "Undo" of a delete
// block was never offered, and counts read "undefined".

import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as api from './api';

const mockFetch = vi.fn();

function answer(body: unknown) {
  mockFetch.mockResolvedValueOnce(
    new Response(JSON.stringify(body), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

const columns = { visibleColumns: ['title'], columnOrder: ['title'], columnWidths: { title: 120 } };
const presets = [{ id: 'p1', name: 'Unread', filters: {} }];
const job = { id: 'cleanup-series', description: 'Tidy series', can_resume: false };

/** name, call, the payload the server puts inside `data`, what the caller must get. */
const calls: Array<[string, () => Promise<unknown>, unknown, unknown]> = [
  ['deleteBook', () => api.deleteBook('b1'), { message: 'deleted', blocked: true }, undefined],
  [
    'patchAudiobookRating',
    () => api.patchAudiobookRating('b1', { overall: 4 }),
    { id: 'b1' },
    undefined,
  ],
  [
    'batchUpdateBooks',
    () => api.batchUpdateBooks(['b1'], {}),
    { updated: 1, failed: 0 },
    undefined,
  ],
  [
    'getBookTags',
    () => api.getBookTags('b1'),
    { media_info: { codec: 'aac' }, tags: {} },
    undefined,
  ],
  [
    'patchBookFile',
    () => api.patchBookFile('b1', 'f1', { skip_scan: true }),
    { id: 'f1', skip_scan: true },
    undefined,
  ],
  [
    'revertToSnapshot',
    () => api.revertToSnapshot('b1', 't'),
    { message: 'Book reverted', book: { id: 'b1' } },
    undefined,
  ],
  [
    'getBookCOWVersions',
    () => api.getBookCOWVersions('b1'),
    { versions: [{ book_id: 'b1', timestamp: 't', data: '{}' }] },
    [{ book_id: 'b1', timestamp: 't', data: '{}' }],
  ],
  ['pruneBookVersions', () => api.pruneBookVersions('b1', 5), { pruned: 3 }, undefined],
  [
    'getBookTagsDetailed',
    () => api.getBookTagsDetailed('b1'),
    { tags: [{ tag: 'x', source: 'user' }] },
    [{ tag: 'x', source: 'user' }],
  ],
  ['bulkUpdateTags', () => api.bulkUpdateTags(['b1'], ['x'], []), { updated: 2 }, 2],
  [
    'getUserColumnConfig',
    () => api.getUserColumnConfig(),
    { key: 'k', value: JSON.stringify(columns) },
    columns,
  ],
  [
    'getSavedFilterPresets',
    () => api.getSavedFilterPresets(),
    { key: 'k', value: JSON.stringify(presets) },
    presets,
  ],
  ['backfillFileHashes', () => api.backfillFileHashes(), { operation_id: 'op1' }, undefined],
  [
    'backfillMetadataHashes',
    () => api.backfillMetadataHashes(),
    { operation_id: 'op2' },
    undefined,
  ],
  ['listMaintenanceJobs', () => api.listMaintenanceJobs(), { jobs: [job] }, [job]],
];

describe('api calls unwrap the {data} envelope', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });
  afterEach(() => mockFetch.mockReset());

  it.each(calls)('%s', async (_name, call, payload, want) => {
    answer({ data: payload });
    expect(await call()).toEqual(want ?? payload);
  });
});

describe('api.ts never hands out a raw response body', () => {
  const source = readFileSync(join(__dirname, 'api.ts'), 'utf8');

  it('returns no response.json() directly', () => {
    expect(source.match(/return \(?(?:await )?\w+\.json\(\).*/g) ?? []).toEqual([]);
  });

  it('reads a parsed body only through unwrapData or its .data', () => {
    const raw: string[] = [];
    for (const m of source.matchAll(/const (\w+)[^=\n]* = \(?await \w+\.json\(\)[^;\n]*;/g)) {
      const rest = source.slice(m.index + m[0].length).split('\n}')[0];
      // An error body is flat ({error, code, status}), read before a throw.
      const errorBody = /\.catch\(/.test(m[0]) || /^\s*throw /.test(rest);
      const inline = /\.json\(\)\)\??\.data\b/.test(m[0]);
      if (!errorBody && !inline && !new RegExp(`\\b${m[1]}\\??\\.data\\b`).test(rest)) {
        raw.push(`${source.slice(0, m.index).split('\n').length}: ${m[0]}`);
      }
    }
    expect(raw).toEqual([]);
  });
});
