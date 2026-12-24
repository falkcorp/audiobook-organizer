// file: web/src/utils/bookFileSegments.test.ts
// guid: b06c72f1-c20b-4592-b9d2-c3aef8edb5b9

import { describe, expect, it } from 'vitest';
import type { BookFile } from '../services/api';
import { bookFileToSegment } from './bookFileSegments';

const stamps = { created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z' };

describe('bookFileToSegment', () => {
  it('keeps the duration in seconds', () => {
    const file: BookFile = {
      ...stamps,
      id: 'f1',
      book_id: 'b1',
      file_path: '/library/a/a.m4b',
      duration: 3660,
      file_size: 100,
      missing: false,
    };
    expect(bookFileToSegment(file)).toMatchObject({
      duration_seconds: 3660,
      size_bytes: 100,
      format: '',
      active: true,
    });
  });

  it('reports an unmeasured duration as 0', () => {
    expect(
      bookFileToSegment({ ...stamps, id: 'f1', book_id: 'b1', file_path: '/a', missing: true })
    ).toMatchObject({ duration_seconds: 0, active: false });
  });
});
