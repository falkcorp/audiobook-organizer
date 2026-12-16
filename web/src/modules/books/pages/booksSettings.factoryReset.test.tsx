// file: web/src/modules/books/pages/booksSettings.factoryReset.test.tsx
// guid: bce8e8e3-e6b5-4fcb-be91-709f898b3372

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { screen } from '@testing-library/react';
import { renderBooksSettingsPanel } from '../../../test/booksSettingsPanel';

vi.mock('../../../components/common/ServerFileBrowser', () => ({
  ServerFileBrowser: () => null,
}));
vi.mock('../../../components/system/SystemInfoTab', () => ({
  SystemInfoTab: () => null,
}));

// The reset no longer runs through the API: it is an offline command, so the
// System Info panel shows how to run it instead of a button and two dialogs.
//
// Ported at F9-03 from pages/Settings.factoryReset.test.tsx (ABO's Settings page, deleted): the
// panel is now rendered as the shell draws /settings/books.system, under booksSettingsSession.
describe('books settings factory reset', () => {
  beforeEach(() => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response(JSON.stringify({ data: {} }), { status: 200 }))
    );
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('replaces the reset button with the command-line note', async () => {
    await renderBooksSettingsPanel('system');

    expect(await screen.findByText('Danger Zone')).toBeInTheDocument();
    expect(screen.getByText(/audiobook-organizer storage reset/)).toBeInTheDocument();
    expect(
      screen.getByText(/runs from the command line with the service stopped/)
    ).toBeInTheDocument();

    expect(screen.queryByRole('button', { name: /factory reset/i })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /reset everything/i })).not.toBeInTheDocument();
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('never posts to a reset route', async () => {
    await renderBooksSettingsPanel('system');
    await screen.findByText('Danger Zone');

    const urls = vi.mocked(fetch).mock.calls.map((c) => String(c[0]));
    expect(urls.some((u) => u.includes('/system/reset') || u.includes('factory-reset'))).toBe(
      false
    );
  });
});
