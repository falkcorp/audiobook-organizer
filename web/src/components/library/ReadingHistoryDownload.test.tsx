// file: web/src/components/library/ReadingHistoryDownload.test.tsx
// guid: be17a895-b487-4989-849b-044df7b16414

import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { ReadingHistoryDownload } from './ReadingHistoryDownload';

describe('ReadingHistoryDownload', () => {
  it('downloads the status the library is showing', () => {
    render(<ReadingHistoryDownload searchQuery="read_status:finished" />);
    fireEvent.click(screen.getByRole('button', { name: 'Download reading history' }));
    const csv = new URL(
      screen.getByRole('menuitem', { name: 'Spreadsheet (CSV)' }).getAttribute('href') ?? '',
      'http://x.test'
    );
    expect(csv.pathname).toBe('/api/v1/me/reading-history');
    expect(csv.searchParams.get('status')).toBe('finished');
    expect(csv.searchParams.get('format')).toBe('csv');
    expect(csv.searchParams.get('tz')).toBeTruthy();
  });

  it.each(['', 'dune', 'read_status:finished author:herbert', '-read_status:finished'])(
    'stays away for the search %j, which the download would not match',
    (searchQuery) => {
      render(<ReadingHistoryDownload searchQuery={searchQuery} />);
      expect(screen.queryByRole('button')).toBeNull();
    }
  );
});
