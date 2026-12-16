// file: web/src/modules/books/pages/booksSettings.session.test.tsx
// guid: 6107a187-b4c1-4c02-b3bd-07553e044af7

// The books settings panels under booksSettingsSession, as the shell's Settings page draws
// /settings/books.<id>: the config load, the save and its refusal, the footer, Reset to
// Defaults and the dialogs the panels open.
//
// Ported at F9-03 from components/settings/settingsSplit.test.tsx, which pinned ABO's own
// Settings page (deleted). What that page did and the shell now does is not re-tested here: the
// tab strip and its ?tab= / #slug deep links (the shell's panel list at /settings/books.<id>),
// the beforeunload guard (the shell's SettingsSessions; books runs with guardNavigation off) and
// the advanced switch (ABO's frame; module.tsx says it does not move to the shell). ABO's floating
// Discard / Save bar did not move: under the shell books' Footer replaces the shell's Save /
// Discard bar, so the Footer carries Discard Changes and its test is here.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { renderBooksSettingsPanel } from '../../../test/booksSettingsPanel';

vi.mock('../../../components/common/ServerFileBrowser', () => ({ ServerFileBrowser: () => null }));
vi.mock('../../../components/system/SystemInfoTab', () => ({ SystemInfoTab: () => null }));

const CONFIG = {
  root_dir: '/library/gotham-archive',
  supported_extensions: ['.m4b', '.mp3'],
  organization_strategy: 'auto',
};

// GET /config is key-shaped: one entry per key with its class (see services/configView.ts).
const viewOf = (values: Record<string, unknown>) => ({
  generation: 1,
  keys: Object.entries(values).map(([name, value]) => ({
    name,
    class: name === 'root_dir' ? 'i' : 'k',
    value,
  })),
});

// A catalogue entry of core's GET /api/core/v1/backups (the backup flip, F8-04a).
const BACKUP = {
  id: 'legacy-backup-year-one',
  name: 'backup-year-one.tar.gz',
  size: 2048,
  created_at: '2026-11-01T00:00:00Z',
  format: 'legacy-abo/0',
  provenance: 'pre_provenance',
};

// The `set` half of each PUT /config body: the keys a save named.
let putBodies: Array<Record<string, unknown>> = [];

/** The books panel `id` (Library unless named), under the session, with its footer and dialogs. */
const renderSettings = (id = 'library') => renderBooksSettingsPanel(id);

const json = (data: unknown) =>
  new Response(JSON.stringify({ data }), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  });

function stubFetch() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url.includes('/config')) {
        if (method === 'PUT') {
          const body = JSON.parse(String(init?.body)) as { set?: Record<string, unknown> };
          putBodies.push(body.set ?? {});
          return json(viewOf({ ...CONFIG, ...body.set }));
        }
        return json(viewOf(CONFIG));
      }
      if (url.includes('/import-paths')) return json({ import_paths: [] });
      if (url.includes('/api/core/v1/backups')) {
        // Core answers the bare body, no `data` envelope.
        return new Response(JSON.stringify({ backups: [BACKUP] }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      return json({});
    })
  );
}

// The Add button next to "Add extension" is the first of two (the exclude-pattern
// field has its own), in document order.
function addExtension(ext: string) {
  fireEvent.change(screen.getByLabelText('Add extension'), { target: { value: ext } });
  fireEvent.click(screen.getAllByRole('button', { name: 'Add' })[0]);
}

describe('books settings under booksSettingsSession', () => {
  beforeEach(() => {
    putBodies = [];
    localStorage.clear();
    stubFetch();
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('loads the server config into the Library panel and enables Save', async () => {
    await renderSettings();
    expect(await screen.findByDisplayValue(CONFIG.root_dir)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Save Settings' })).toBeEnabled();
    expect(await screen.findByText(BACKUP.name)).toBeInTheDocument();
  });

  it('shows the footer actions', async () => {
    await renderSettings();
    await screen.findByDisplayValue(CONFIG.root_dir);
    for (const name of [
      'Export Settings',
      'Import Settings',
      'Reset to Defaults',
      'Discard Changes',
      'Save Settings',
    ]) {
      expect(screen.getByRole('button', { name })).toBeInTheDocument();
    }
  });

  it('saves the edited settings with a PUT and reports success', async () => {
    await renderSettings();
    await screen.findByDisplayValue(CONFIG.root_dir);
    addExtension('.flac');
    await screen.findByText('.flac');

    fireEvent.click(screen.getByRole('button', { name: 'Save Settings' }));
    expect(await screen.findByText('Settings saved successfully!')).toBeInTheDocument();
    expect(putBodies).toHaveLength(1);
    // A save names only the keys that moved: the untouched library root is not sent.
    expect(putBodies[0]).not.toHaveProperty('root_dir');
    expect(putBodies[0].supported_extensions).toEqual(['.flac', '.m4b', '.mp3']);
  });

  it('Discard Changes is off until an edit, then puts the loaded config back without a save', async () => {
    await renderSettings();
    const field = await screen.findByDisplayValue(CONFIG.root_dir);
    const discard = screen.getByRole('button', { name: 'Discard Changes' });
    expect(discard).toBeDisabled();

    fireEvent.change(field, { target: { value: '/library/blackgate' } });
    addExtension('.flac');
    await screen.findByText('.flac');
    expect(screen.getByDisplayValue('/library/blackgate')).toBeInTheDocument();
    expect(discard).toBeEnabled();

    fireEvent.click(discard);
    expect(await screen.findByDisplayValue(CONFIG.root_dir)).toBeInTheDocument();
    expect(screen.queryByDisplayValue('/library/blackgate')).not.toBeInTheDocument();
    expect(screen.queryByText('.flac')).not.toBeInTheDocument();
    expect(discard).toBeDisabled();
    expect(putBodies).toHaveLength(0);
  });

  it('Discard Changes after a save goes back to what was saved, not to the first load', async () => {
    await renderSettings();
    await screen.findByDisplayValue(CONFIG.root_dir);
    addExtension('.flac');
    await screen.findByText('.flac');
    fireEvent.click(screen.getByRole('button', { name: 'Save Settings' }));
    await screen.findByText('Settings saved successfully!');
    const discard = screen.getByRole('button', { name: 'Discard Changes' });
    await waitFor(() => expect(discard).toBeDisabled());

    addExtension('.ogg');
    await screen.findByText('.ogg');
    fireEvent.click(discard);
    await waitFor(() => expect(screen.queryByText('.ogg')).not.toBeInTheDocument());
    expect(screen.getByText('.flac')).toBeInTheDocument();
  });

  it('refuses to save a blank library path and says why', async () => {
    await renderSettings();
    const field = await screen.findByDisplayValue(CONFIG.root_dir);
    fireEvent.change(field, { target: { value: '   ' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Settings' }));
    expect(await screen.findByText('Library path is required.')).toBeInTheDocument();
    expect(putBodies).toHaveLength(0);
  });

  it('puts the defaults back after Reset to Defaults is confirmed', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    await renderSettings();
    await screen.findByDisplayValue(CONFIG.root_dir);
    fireEvent.click(screen.getByRole('button', { name: 'Reset to Defaults' }));
    expect(await screen.findByDisplayValue('/path/to/audiobooks/library')).toBeInTheDocument();
  });

  it('opens the restore dialog for a listed backup', async () => {
    await renderSettings();
    await screen.findByText(BACKUP.name);
    fireEvent.click(screen.getByRole('button', { name: 'Restore' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Restore Backup')).toBeInTheDocument();
    expect(within(dialog).getByText(BACKUP.name)).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });

  it('opens and cancels the add-import-path dialog from the Paths panel', async () => {
    await renderSettings('paths');
    fireEvent.click(await screen.findByRole('button', { name: 'Add Import Path' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Add Import Path (Watch Location)')).toBeInTheDocument();
    expect(within(dialog).getByRole('button', { name: 'Add Path' })).toBeDisabled();
    fireEvent.change(within(dialog).getByLabelText('Folder Path'), {
      target: { value: '/incoming/arkham' },
    });
    expect(within(dialog).getByRole('button', { name: 'Add Path' })).toBeEnabled();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });
});
