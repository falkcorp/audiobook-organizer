// file: web/src/components/review/repairs/rowHelpers.changeSummary.test.ts
// guid: b4a3f0c4-5e05-44d3-9c5b-654545c7faea

import { describe, expect, it } from 'vitest';
import type { RepairRow } from '../../../services/api';
import { changeSummary } from './rowHelpers';

describe('changeSummary', () => {
  it('shows file sizes as sizes and leaves out a path that stays', () => {
    const row = {
      current: { file_path: '/lib/a.mp3', file_size: '5242880' },
      proposed: { file_path: '/lib/a.mp3', file_size: '2147483648' },
    } as unknown as RepairRow;
    expect(changeSummary(row)).toBe('file_size: 5 MB → 2.0 GB');
  });
});
