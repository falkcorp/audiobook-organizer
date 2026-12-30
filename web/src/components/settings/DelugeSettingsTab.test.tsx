// file: web/src/components/settings/DelugeSettingsTab.test.tsx
// guid: 333780a3-eba8-4978-9f00-8866eed4cfa7

import { afterEach, describe, expect, it, vi } from 'vitest';
import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { renderWithProviders } from '../../test/renderWithProviders';
import { loginPageWithJsonBody } from '../../test/loginRedirect';
import DelugeSettingsTab from './DelugeSettingsTab';

afterEach(() => {
  vi.unstubAllGlobals();
});

// The server wraps every success as { data: ... } and every failure as
// { error, code, status }.
const envelope = (data: unknown, status = 200) =>
  new Response(JSON.stringify({ data }), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
const failure = (error: string, status: number) =>
  new Response(JSON.stringify({ error, status }), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });

const configured = envelope({ configured: true, url: 'http://deluge.invalid' });

describe('DelugeSettingsTab', () => {
  it('reads the configured state from the { data } envelope', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => configured.clone())
    );
    renderWithProviders(<DelugeSettingsTab />);
    expect(await screen.findByText('Configured')).toBeInTheDocument();
  });

  it('does not report a connection when the test call is answered with a login page', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) =>
        url.endsWith('/deluge/status')
          ? configured.clone()
          : loginPageWithJsonBody({ data: { connected: true } })
      )
    );
    const user = userEvent.setup();
    renderWithProviders(<DelugeSettingsTab />);

    const button = screen.getByRole('button', { name: /test connection/i });
    await waitFor(() => expect(button).toBeEnabled());
    await user.click(button);

    expect(
      await screen.findByText(/connection failed: .*session has expired/i)
    ).toBeInTheDocument();
    expect(screen.queryByText(/connected to deluge successfully/i)).not.toBeInTheDocument();
  });

  it('shows the server reason when the test call fails with a 502', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) =>
        url.endsWith('/deluge/status') ? configured.clone() : failure('login refused', 502)
      )
    );
    const user = userEvent.setup();
    renderWithProviders(<DelugeSettingsTab />);

    const button = screen.getByRole('button', { name: /test connection/i });
    await waitFor(() => expect(button).toBeEnabled());
    await user.click(button);

    expect(await screen.findByText(/connection failed: login refused/i)).toBeInTheDocument();
  });

  it('shows an error when the status call fails', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => failure('db down', 500))
    );
    renderWithProviders(<DelugeSettingsTab />);
    expect(await screen.findByText(/failed to load deluge status/i)).toBeInTheDocument();
  });

  it('shows an error when the torrents call fails', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) =>
        url.endsWith('/deluge/status') ? configured.clone() : failure('no client', 502)
      )
    );
    const user = userEvent.setup();
    renderWithProviders(<DelugeSettingsTab />);

    const button = screen.getByRole('button', { name: /view torrents/i });
    await waitFor(() => expect(button).toBeEnabled());
    await user.click(button);

    expect(await screen.findByText(/failed to load torrents: no client/i)).toBeInTheDocument();
    expect(screen.queryByText(/^Torrents \(/)).not.toBeInTheDocument();
  });

  it('shows an error, not a result, when the import call is answered with a login page', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) =>
        url.endsWith('/deluge/status')
          ? configured.clone()
          : loginPageWithJsonBody({ data: { total: 3, imported: 3, failed: 0 } })
      )
    );
    const user = userEvent.setup();
    renderWithProviders(<DelugeSettingsTab />);

    await user.click(screen.getByRole('button', { name: /import unimported/i }));

    expect(await screen.findByText(/session has expired/i)).toBeInTheDocument();
    expect(screen.queryByText(/Imported:/)).not.toBeInTheDocument();
  });

  it('shows the import counts from the { data } envelope', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) =>
        url.endsWith('/discovery/import')
          ? envelope({ total: 3, imported: 2, failed: 1 })
          : configured.clone()
      )
    );
    const user = userEvent.setup();
    renderWithProviders(<DelugeSettingsTab />);

    await user.click(screen.getByRole('button', { name: /import unimported/i }));
    expect(await screen.findByText(/Total: 3/)).toBeInTheDocument();
  });

  describe('the download/deluge instance (Web URL and password)', () => {
    const inst = (over: Record<string, unknown> = {}) => ({
      kind: 'download',
      id: 'deluge',
      adapter: 'core.deluge',
      name: 'Deluge',
      enabled: true,
      priority: 0,
      origin: 'stored',
      local: false,
      settings: { url: 'http://deluge.invalid:8112' },
      secrets_set: { password: true, daemon_password: false },
      limits: {},
      version: 7,
      stored: true,
      ...over,
    });
    const json = (body: unknown, status = 200) =>
      new Response(JSON.stringify(body), {
        status,
        headers: { 'Content-Type': 'application/json' },
      });
    const notFound = () =>
      new Response(
        JSON.stringify({
          type: 'about:blank',
          title: 'nf',
          status: 404,
          code: 'not_found',
          request_id: 'r',
        }),
        { status: 404, headers: { 'Content-Type': 'application/problem+json' } }
      );
    /** Routes legacy and core calls; records core writes. */
    const stub = (instance: unknown, onWrite?: (method: string, body: unknown) => Response) => {
      const writes: { method: string; path: string; body: unknown }[] = [];
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const req =
            input instanceof Request
              ? input
              : new Request(new URL(String(input), 'http://localhost'), init);
          const path = new URL(req.url).pathname;
          if (path.endsWith('/deluge/status')) return configured.clone();
          if (
            path === '/api/core/v1/integrations/download/instances/deluge' &&
            req.method === 'GET'
          ) {
            return instance ? json(instance) : notFound();
          }
          if (path.startsWith('/api/core/v1/integrations/download/instances')) {
            const body = JSON.parse(await req.clone().text());
            writes.push({ method: req.method, path, body });
            return onWrite
              ? onWrite(req.method, body)
              : json(inst({ version: 8 }), req.method === 'POST' ? 201 : 200);
          }
          return failure('unexpected ' + path, 500);
        })
      );
      return writes;
    };

    it('shows the instance URL and that a password is saved, and never calls PUT /config', async () => {
      const writes = stub(inst());
      renderWithProviders(<DelugeSettingsTab />);
      await waitFor(() =>
        expect(screen.getByLabelText('Deluge Web URL')).toHaveValue('http://deluge.invalid:8112')
      );
      expect(screen.getByText(/A password is saved/)).toBeInTheDocument();
      expect(writes).toHaveLength(0);
    });

    it('saves the URL and a typed password with the instance PUT, carrying the version', async () => {
      const writes = stub(inst());
      const user = userEvent.setup();
      renderWithProviders(<DelugeSettingsTab />);
      const url = await screen.findByLabelText('Deluge Web URL');
      await waitFor(() => expect(url).toHaveValue('http://deluge.invalid:8112'));
      await user.clear(url);
      await user.type(url, 'http://batcave:8112');
      await user.type(screen.getByLabelText('Deluge Web password'), 'alfred');
      await user.click(screen.getByRole('button', { name: 'Save connection' }));
      expect(await screen.findByText('Deluge connection saved.')).toBeInTheDocument();
      expect(writes).toHaveLength(1);
      expect(writes[0].method).toBe('PUT');
      expect(writes[0].body).toMatchObject({
        version: 7,
        settings: { url: 'http://batcave:8112' },
        secrets: { password: 'alfred' },
      });
    });

    it('creates the instance when there is none', async () => {
      const writes = stub(null);
      const user = userEvent.setup();
      renderWithProviders(<DelugeSettingsTab />);
      const url = await screen.findByLabelText('Deluge Web URL');
      await waitFor(() => expect(url).toBeEnabled());
      await user.type(url, 'http://batcave:8112');
      await user.click(screen.getByRole('button', { name: 'Save connection' }));
      await screen.findByText('Deluge connection saved.');
      expect(writes[0].method).toBe('POST');
      expect(writes[0].body).toMatchObject({
        id: 'deluge',
        adapter: 'core.deluge',
        settings: { url: 'http://batcave:8112' },
      });
      expect(writes[0].body).not.toHaveProperty('secrets');
    });

    it('shows a refused save', async () => {
      stub(
        inst(),
        () =>
          new Response(
            JSON.stringify({
              type: 'about:blank',
              title: 'x',
              status: 422,
              code: 'invalid',
              request_id: 'r',
              detail: 'url must be http(s)',
            }),
            { status: 422, headers: { 'Content-Type': 'application/problem+json' } }
          )
      );
      const user = userEvent.setup();
      renderWithProviders(<DelugeSettingsTab />);
      const url = await screen.findByLabelText('Deluge Web URL');
      await waitFor(() => expect(url).toHaveValue('http://deluge.invalid:8112'));
      await user.type(url, 'x');
      await user.click(screen.getByRole('button', { name: 'Save connection' }));
      expect(await screen.findByTestId('deluge-instance-error')).toHaveTextContent(
        'url must be http(s)'
      );
    });

    it('a lock the instance reports keeps the URL read-only and names it', async () => {
      stub(inst({ locked: { url: 'env DELUGE_WEB_URL' } }));
      renderWithProviders(<DelugeSettingsTab />);
      await waitFor(() =>
        expect(screen.getByLabelText('Deluge Web URL')).toHaveValue('http://deluge.invalid:8112')
      );
      expect(screen.getByLabelText('Deluge Web URL')).toBeDisabled();
      expect(
        screen.getByText(/^Locked: set by the DELUGE_WEB_URL environment variable/)
      ).toBeInTheDocument();
    });

    it('lists a config-level lock (move storage) by name', async () => {
      stub(inst());
      renderWithProviders(
        <DelugeSettingsTab
          envLocked={['deluge_move_enabled', 'deluge_web_password']}
          settingLocks={{
            deluge_move_enabled: 'env DELUGE_MOVE_ENABLED',
            deluge_web_password: 'env DELUGE_WEB_PASSWORD',
          }}
        />
      );
      await screen.findByText('Configured');
      expect(screen.getByText('Move storage enabled')).toBeInTheDocument();
      expect(screen.getByText('Web password')).toBeInTheDocument();
      expect(screen.queryByText('Discovery label')).not.toBeInTheDocument();
    });
  });

  it('offers the import dialog on finished downloads only', async () => {
    const row = (name: string, extra: object) => ({
      hash: `${name}0123456789`,
      name,
      save_path: '/container/done',
      content_path: `/downloads/done/${name}`,
      state: 'Seeding',
      progress: 100,
      ...extra,
    });
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) =>
        url.endsWith('/deluge/status')
          ? configured.clone()
          : envelope({
              torrents: {
                a: row('Night & Day', {}),
                b: row('Still Coming', { state: 'Downloading', progress: 40 }),
                c: row('On The Move', { state: 'Moving' }),
              },
            })
      )
    );
    const user = userEvent.setup();
    renderWithProviders(<DelugeSettingsTab />);
    const button = screen.getByRole('button', { name: /view torrents/i });
    await waitFor(() => expect(button).toBeEnabled());
    await user.click(button);

    expect(await screen.findByText('Still Coming')).toBeInTheDocument();
    const links = screen.getAllByRole('link', { name: /^Import / });
    expect(links).toHaveLength(1);
    expect(links[0]).toHaveAccessibleName('Import Night & Day');
    const to = new URL(links[0].getAttribute('href')!, 'http://x');
    expect(to.pathname).toMatch(/library$/);
    expect(to.searchParams.get('import')).toBe('1');
    expect(to.searchParams.get('import_path')).toBe('/downloads/done/Night & Day');
  });
});
