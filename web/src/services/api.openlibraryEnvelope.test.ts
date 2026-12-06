// file: web/src/services/api.openlibraryEnvelope.test.ts
// version: 1.0.0
// guid: 5d1e8a37-2c4b-4f90-9e6a-0b7c3f2d81a4
// last-edited: 2026-12-06

// The Open Library handlers answer inside the {data: …} envelope. Until
// 2026-12-06 the client returned the raw body, so the settings panel read
// status/uploaded_files one level too high and showed "No data" over a store
// holding 55M editions, and the start calls' operation_id never reached the bell.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { deleteOLDumpData, getOLDumpStatus, startOLDumpDownload, startOLDumpImport } from './api';

const mockFetch = vi.fn();

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const statusPayload = {
  enabled: true,
  status: {
    editions: { download_progress: 0, import_progress: 1, record_count: 55654832 },
    authors: { download_progress: 0, import_progress: 1, record_count: 15015896 },
    works: { download_progress: 0, import_progress: 1, record_count: 40741829 },
  },
  downloads: {},
  uploaded_files: {
    editions: { filename: 'ol_dump_editions_latest.txt.gz', size: 1, mod_time: '' },
  },
};

describe('Open Library API calls unwrap the response envelope', () => {
  beforeEach(() => {
    global.fetch = mockFetch as unknown as typeof fetch;
  });
  afterEach(() => mockFetch.mockReset());

  it('getOLDumpStatus returns the payload inside data', async () => {
    mockFetch.mockResolvedValueOnce(json({ data: statusPayload }));
    const got = await getOLDumpStatus();
    expect(got.status?.editions.record_count).toBe(55654832);
    expect(got.uploaded_files?.editions.filename).toBe('ol_dump_editions_latest.txt.gz');
  });

  it('getOLDumpStatus still accepts a bare body', async () => {
    mockFetch.mockResolvedValueOnce(json(statusPayload));
    const got = await getOLDumpStatus();
    expect(got.status?.works.record_count).toBe(40741829);
  });

  it('startOLDumpDownload and startOLDumpImport return the operation id', async () => {
    mockFetch.mockResolvedValueOnce(
      json(
        { data: { message: 'download started', types: ['editions'], operation_id: 'op-d' } },
        202
      )
    );
    expect((await startOLDumpDownload()).operation_id).toBe('op-d');

    mockFetch.mockResolvedValueOnce(
      json({ data: { message: 'import started', types: ['editions'], operation_id: 'op-i' } }, 202)
    );
    expect((await startOLDumpImport()).operation_id).toBe('op-i');
  });

  it('deleteOLDumpData returns the message inside data', async () => {
    mockFetch.mockResolvedValueOnce(json({ data: { message: 'data deleted' } }));
    expect((await deleteOLDumpData()).message).toBe('data deleted');
  });
});
