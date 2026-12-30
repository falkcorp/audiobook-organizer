// file: web/src/components/review/repairs/audibleExport.test.ts
// guid: a977858a-dc9c-4268-9d4c-09fce7842311

import { describe, expect, it } from 'vitest';
import { readAudibleExport } from './audibleExport';

const TITLE = {
  asin: 'B0GOTHAM01',
  title: 'Year One',
  authors: [{ asin: 'A1', name: 'Frank Miller' }],
  narrators: 'Bruce Wayne, Selina Kyle',
  runtime_length_min: 240,
  is_finished: false,
  percent_complete: 40,
  publisher_summary: 'long text',
  purchase_date: '2020-01-01',
  listening_status: { finished_at_timestamp: null, time_remaining_seconds: 8640, percent_complete: 40, last_device: 'phone' },
};
const SLIM = {
  asin: 'B0GOTHAM01',
  title: 'Year One',
  authors: ['Frank Miller'],
  narrators: 'Bruce Wayne, Selina Kyle',
  runtime_length_min: 240,
  is_finished: false,
  percent_complete: 40,
  listening_status: { time_remaining_seconds: 8640, percent_complete: 40 },
};

describe('readAudibleExport', () => {
  it.each([
    ['a list', [TITLE]],
    ['an object with items', { items: [TITLE], account: 'private' }],
  ])('keeps only the fields the import reads, from %s', (_, file) => {
    expect(readAudibleExport(JSON.stringify(file))).toEqual([SLIM]);
  });

  it('refuses a file that is not JSON, and one with no titles', () => {
    expect(() => readAudibleExport('asin,title')).toThrow(/not JSON/);
    expect(() => readAudibleExport('{"items":[]}')).toThrow(/No Audible titles/);
    expect(() => readAudibleExport('[1, null, {"x":1}]')).toThrow(/No Audible titles/);
  });
});
