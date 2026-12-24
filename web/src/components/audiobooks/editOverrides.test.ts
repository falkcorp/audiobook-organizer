// file: web/src/components/audiobooks/editOverrides.test.ts
// guid: 0b9d3f62-5a17-4c8e-b3d4-6e2a91c7f850

import { describe, it, expect } from 'vitest';
import { buildOverrides, FIELD_TO_API, librarySavePayload } from './editOverrides';
import type { Audiobook } from '../../types';

const book = {
  id: 'b1',
  title: 'The Long Halloween',
  author: 'Bruce Wayne',
  series: 'Year One',
  series_number: 2,
  year: 1996,
} as unknown as Audiobook;

describe('buildOverrides', () => {
  it('sends a lock-only override for a toggled field that was not edited', () => {
    const out = buildOverrides(book, new Set(), { title: true });
    expect(out).toEqual({ title: { locked: true } });
    expect('value' in out.title).toBe(false);
  });

  it('sends a lock-only unlock', () => {
    expect(buildOverrides(book, new Set(), { author: false })).toEqual({
      author_name: { locked: false },
    });
  });

  it('sends locked: false with the value for an edited, explicitly unlocked field', () => {
    const edited = { ...book, title: 'Dark Victory' } as Audiobook;
    expect(buildOverrides(edited, new Set(['title']), { title: false })).toEqual({
      title: { value: 'Dark Victory', locked: false },
    });
  });

  it('locks an edited field by default', () => {
    const edited = { ...book, title: 'Dark Victory' } as Audiobook;
    expect(buildOverrides(edited, new Set(['title']), {})).toEqual({
      title: { value: 'Dark Victory', locked: true },
    });
  });

  it('ignores a field with no API mapping', () => {
    expect(buildOverrides(book, new Set(['track_number']), { disk_number: true })).toEqual({});
  });

  it('sends null for an emptied year, not the loaded release year', () => {
    const edited = {
      ...book,
      year: undefined,
      audiobook_release_year: 1996,
    } as unknown as Audiobook;
    expect(buildOverrides(edited, new Set(['year']), {})).toEqual({
      audiobook_release_year: { value: null, locked: true },
    });
  });

  it('locks an edited ASIN and toggles its lock alone', () => {
    const edited = { ...book, asin: 'B000000001' } as Audiobook;
    expect(buildOverrides(edited, new Set(['asin']), {})).toEqual({
      asin: { value: 'B000000001', locked: true },
    });
    expect(buildOverrides(book, new Set(), { asin: true })).toEqual({ asin: { locked: true } });
  });

  it('keeps the year and series number value mapping', () => {
    const edited = { ...book, year: 2001, series_number: undefined } as unknown as Audiobook;
    expect(buildOverrides(edited, new Set(['year', 'series_number']), {})).toEqual({
      audiobook_release_year: { value: 2001, locked: true },
      series_position: { value: null, locked: true },
    });
  });

  it('maps every lockable form field to a distinct API key', () => {
    const keys = Object.values(FIELD_TO_API);
    expect(new Set(keys).size).toBe(keys.length);
    expect(Object.keys(FIELD_TO_API)).toEqual(
      expect.arrayContaining(['title', 'author', 'series', 'series_number', 'year', 'description'])
    );
  });
});

describe('librarySavePayload', () => {
  const stored = { ...book, asin: 'B000000001' } as Audiobook;

  it('leaves ASIN out when the user did not edit it', () => {
    const payload = librarySavePayload(stored, new Set(['title']), {});
    expect('asin' in payload).toBe(false);
    expect(payload.title).toBe(stored.title);
    expect(payload.overrides).toBeUndefined();
  });

  it('sends an edited ASIN, including a cleared one', () => {
    expect(librarySavePayload(stored, new Set(['asin']), {}).asin).toBe('B000000001');
    expect(librarySavePayload({ ...stored, asin: '' }, new Set(['asin']), {}).asin).toBe('');
  });

  it('locks ASIN without sending its loaded value', () => {
    const payload = librarySavePayload(stored, new Set(), { asin: true });
    expect('asin' in payload).toBe(false);
    expect(payload.overrides).toEqual({ asin: { locked: true } });
  });
});
