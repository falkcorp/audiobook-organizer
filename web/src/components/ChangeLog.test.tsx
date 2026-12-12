// file: web/src/components/ChangeLog.test.tsx
// version: 1.3.1
// guid: 6e2f1a4c-9b3d-4e7a-8c1f-5d2b6a9e0f3c
// last-edited: 2026-12-12

import { afterEach, describe, it, expect, vi } from 'vitest';
import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { renderWithProviders } from '../test/renderWithProviders';
import { ChangeLog } from './ChangeLog';
import { ToastProvider } from './toast/ToastProvider';
import { loginPageResponse } from '../test/loginRedirect';
import { fetchActivity } from '../services/activityApi';
import type { ActivityEntry } from '../services/activityApi';

// The write-back after a revert renames files only for a caller who holds
// library.organize; each test sets what the hook answers.
const organize = vi.hoisted(() => ({ allowed: true }));
vi.mock('../hooks/useCanOrganizeLibrary', () => ({
  useCanOrganizeLibrary: () => organize.allowed,
}));

vi.mock('../services/activityApi', async () => {
  const actual =
    await vi.importActual<typeof import('../services/activityApi')>('../services/activityApi');
  return {
    ...actual,
    fetchActivity: vi.fn(),
  };
});

describe('ChangeLog', () => {
  const tagWriteEntry: ActivityEntry = {
    id: 'a1',
    timestamp: '2026-08-23T10:00:00Z',
    tier: 'change',
    type: 'tag_write',
    level: 'info',
    source: 'test',
    summary: 'Wrote tags',
  };

  const importEntry: ActivityEntry = {
    id: 'a2',
    timestamp: '2026-08-23T09:00:00Z',
    tier: 'change',
    type: 'import',
    level: 'info',
    source: 'test',
    summary: 'Imported book',
  };

  it('gives an actionable entry a real, keyboard-reachable "Compare snapshot" button', async () => {
    vi.mocked(fetchActivity).mockResolvedValue({
      entries: [tagWriteEntry],
      total: 1,
    });
    const onCompareSnapshot = vi.fn();
    const user = userEvent.setup();

    renderWithProviders(<ChangeLog bookId="book1" onCompareSnapshot={onCompareSnapshot} />);

    // Tab-reachable: this is the only focusable element on the page, so a
    // single Tab from body must land on it. A tabIndex of -1 (or no
    // tabIndex at all on a non-button element) would fail this.
    await user.tab();
    const compareButton = screen.getByRole('button', { name: /compare snapshot/i });
    expect(compareButton).toHaveFocus();

    await user.keyboard('{Enter}');
    expect(onCompareSnapshot).toHaveBeenCalledTimes(1);
    expect(onCompareSnapshot).toHaveBeenCalledWith(tagWriteEntry.timestamp);

    await user.keyboard(' ');
    expect(onCompareSnapshot).toHaveBeenCalledTimes(2);

    // The row's own content must still be announced normally -- it must NOT
    // be swallowed by an aria-label on an ancestor role="button".
    expect(screen.getByText('Wrote tags')).toBeInTheDocument();
    expect(screen.getByText('Tag Write')).toBeInTheDocument();
  });

  it('renders no "Compare snapshot" button for a non-actionable entry', async () => {
    vi.mocked(fetchActivity).mockResolvedValue({
      entries: [importEntry],
      total: 1,
    });

    renderWithProviders(<ChangeLog bookId="book1" onCompareSnapshot={vi.fn()} />);

    await waitFor(() => {
      expect(screen.getByText('Imported book')).toBeInTheDocument();
    });

    expect(screen.queryByRole('button', { name: /compare snapshot/i })).not.toBeInTheDocument();
  });

  it('pressing Enter on the Revert button does not double-fire onCompareSnapshot', async () => {
    // idx > 0 is required for the Revert button to render, so pad with a
    // leading non-revertable entry ahead of the actionable one under test.
    vi.mocked(fetchActivity).mockResolvedValue({
      entries: [importEntry, tagWriteEntry],
      total: 2,
    });
    const onCompareSnapshot = vi.fn();
    const user = userEvent.setup();

    renderWithProviders(<ChangeLog bookId="book1" onCompareSnapshot={onCompareSnapshot} />);

    const revertButton = await screen.findByRole('button', { name: /revert/i });
    revertButton.focus();
    expect(revertButton).toHaveFocus();

    await user.keyboard('{Enter}');

    expect(onCompareSnapshot).not.toHaveBeenCalled();

    // Anti-over-suppression: the Compare button's own Enter handling still
    // fires exactly once for a known-good input once the guard above is in
    // place (i.e. this isn't a global keydown suppressor gone too broad).
    const compareButton = screen.getByRole('button', { name: /compare snapshot/i });
    compareButton.focus();
    await user.keyboard('{Enter}');
    expect(onCompareSnapshot).toHaveBeenCalledTimes(1);
    expect(onCompareSnapshot).toHaveBeenCalledWith(tagWriteEntry.timestamp);
  });

  it('does not double-fire onCompareSnapshot when the Compare button is clicked with a mouse', async () => {
    vi.mocked(fetchActivity).mockResolvedValue({
      entries: [tagWriteEntry],
      total: 1,
    });
    const onCompareSnapshot = vi.fn();
    const user = userEvent.setup();

    renderWithProviders(<ChangeLog bookId="book1" onCompareSnapshot={onCompareSnapshot} />);

    const compareButton = await screen.findByRole('button', { name: /compare snapshot/i });
    await user.click(compareButton);

    // The button's click bubbles up to the row's own onClick (also wired to
    // onCompareSnapshot) unless the button's handler stops propagation.
    expect(onCompareSnapshot).toHaveBeenCalledTimes(1);
  });

  describe('revert write-back failure', () => {
    afterEach(() => {
      vi.unstubAllGlobals();
      organize.allowed = true;
    });

    it.each([
      [true, true],
      [false, false],
    ])(
      'asks the write-back to rename files only when the caller may organize (may organize: %s)',
      async (allowed, wantRename) => {
        organize.allowed = allowed;
        vi.mocked(fetchActivity).mockResolvedValue({
          entries: [importEntry, tagWriteEntry],
          total: 2,
        });
        const fetchMock = vi.fn(
          async (_url: string, _init?: RequestInit) => new Response('{}', { status: 200 })
        );
        vi.stubGlobal('fetch', fetchMock);
        const user = userEvent.setup();

        renderWithProviders(
          <ToastProvider>
            <ChangeLog bookId="book1" onRevert={vi.fn()} />
          </ToastProvider>
        );

        await user.click(await screen.findByRole('button', { name: /revert/i }));

        const writeBack = () =>
          fetchMock.mock.calls.find(([u]) => String(u).endsWith('/write-back'));
        await waitFor(() => expect(writeBack()).toBeDefined());
        expect(JSON.parse(String(writeBack()?.[1]?.body))).toEqual({ rename: wantRename });
      }
    );

    it("shows the server's reason when the write-back (rename:true) is refused", async () => {
      vi.mocked(fetchActivity).mockResolvedValue({
        entries: [importEntry, tagWriteEntry],
        total: 2,
      });
      const reason =
        'rename refused before any move: two files would be renamed to the same target';
      const fetchMock = vi.fn(async (url: string) => {
        if (url.endsWith('/revert-metadata')) {
          return new Response('{}', { status: 200 });
        }
        return new Response(JSON.stringify({ error: reason, code: 'rename_refused' }), {
          status: 409,
          headers: { 'Content-Type': 'application/json' },
        });
      });
      vi.stubGlobal('fetch', fetchMock);
      const onRevert = vi.fn();
      const user = userEvent.setup();

      renderWithProviders(
        <ToastProvider>
          <ChangeLog bookId="book1" onRevert={onRevert} />
        </ToastProvider>
      );

      await user.click(await screen.findByRole('button', { name: /revert/i }));

      expect(await screen.findByText(new RegExp(reason))).toBeInTheDocument();
      expect(screen.getByText(/writing it to the files failed/i)).toBeInTheDocument();
      const writeBackCall = fetchMock.mock.calls.find(([u]) => String(u).endsWith('/write-back'));
      expect(writeBackCall).toBeDefined();
      // The revert itself landed, so the parent still refreshes.
      expect(onRevert).toHaveBeenCalledTimes(1);
    });

    it('does not treat a login-page answer to the revert as success', async () => {
      vi.mocked(fetchActivity).mockResolvedValue({
        entries: [importEntry, tagWriteEntry],
        total: 2,
      });
      const fetchMock = vi.fn(async () => loginPageResponse());
      vi.stubGlobal('fetch', fetchMock);
      const onRevert = vi.fn();
      const user = userEvent.setup();

      renderWithProviders(
        <ToastProvider>
          <ChangeLog bookId="book1" onRevert={onRevert} />
        </ToastProvider>
      );

      await user.click(await screen.findByRole('button', { name: /revert/i }));

      expect(await screen.findByText(/Revert failed: .*session has expired/)).toBeInTheDocument();
      // The write-back must not run after a revert that never reached the server.
      expect(fetchMock).toHaveBeenCalledTimes(1);
      expect(onRevert).not.toHaveBeenCalled();
    });

    it('shows the HTTP status when a failed response has no body', async () => {
      vi.mocked(fetchActivity).mockResolvedValue({
        entries: [importEntry, tagWriteEntry],
        total: 2,
      });
      vi.stubGlobal(
        'fetch',
        vi.fn(async () => new Response('', { status: 500 }))
      );
      const user = userEvent.setup();

      renderWithProviders(
        <ToastProvider>
          <ChangeLog bookId="book1" />
        </ToastProvider>
      );

      await user.click(await screen.findByRole('button', { name: /revert/i }));

      expect(await screen.findByText(/Revert failed: HTTP 500/)).toBeInTheDocument();
    });
  });
});
