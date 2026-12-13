// file: web/src/components/settings/NotificationsTab.test.tsx
// guid: adeb27e3-fafa-4a13-9f38-9b30d3426f74

import { render, screen, fireEvent, waitFor, within } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { MemoryRouter } from 'react-router';
import NotificationsTab, { nextWebhookId } from './NotificationsTab';
import { coreJson, coreProblem, stubCoreFetch } from '../../test/coreFetch';
import {
  resetCoreIntegrationsClientForTest,
  type IntegrationInstance,
} from '../../services/coreIntegrations';

const webhook: IntegrationInstance = {
  kind: 'notify',
  id: 'webhook-1',
  adapter: 'core.webhook',
  name: 'Webhook 1',
  enabled: true,
  priority: 0,
  origin: 'stored',
  local: false,
  settings: { url: 'https://hooks.example/abo' },
  secrets_set: { secret: true, token: false },
  limits: {},
  version: 4,
  stored: true,
};
const email: IntegrationInstance = {
  ...webhook,
  id: 'email',
  adapter: 'core.email',
  name: 'E-mail',
  settings: {
    host: 'smtp.example',
    port: 587,
    from: 'abo@example',
    to: ['a@example', 'b@example'],
  },
  secrets_set: { password: false },
};
const page = (items: IntegrationInstance[]) =>
  coreJson({ items, count: items.length, limit: 500, offset: 0, total: items.length });

const renderTab = () =>
  render(
    <MemoryRouter>
      <NotificationsTab />
    </MemoryRouter>
  );

describe('NotificationsTab', () => {
  beforeEach(() => resetCoreIntegrationsClientForTest());
  afterEach(() => vi.unstubAllGlobals());

  it('lists the notify instances and never calls /api/v1/plugins', async () => {
    const { fetchMock } = stubCoreFetch({
      'GET /integrations/notify/instances': page([webhook, email]),
    });
    renderTab();
    expect(screen.getByTestId('notify-loading')).toBeInTheDocument();
    const card = await screen.findByTestId('notify-webhook-1');
    expect(within(card).getByLabelText('URL')).toHaveValue('https://hooks.example/abo');
    expect(
      within(screen.getByTestId('notify-email')).getByLabelText('To (comma separated)')
    ).toHaveValue('a@example, b@example');
    const urls = fetchMock.mock.calls.map((c) => String(c[0] instanceof Request ? c[0].url : c[0]));
    expect(urls.some((u) => u.includes('/api/v1/plugins'))).toBe(false);
  });

  it('shows the empty state', async () => {
    stubCoreFetch({ 'GET /integrations/notify/instances': page([]) });
    renderTab();
    expect(await screen.findByTestId('notify-empty')).toBeInTheDocument();
  });

  it('shows the load error, not the empty state', async () => {
    stubCoreFetch({
      'GET /integrations/notify/instances': coreProblem(500, 'internal', 'store down'),
    });
    renderTab();
    expect(await screen.findByTestId('notify-error')).toHaveTextContent('store down');
    expect(screen.queryByTestId('notify-empty')).toBeNull();
  });

  it('Save PUTs the edited URL and a typed secret, with the version', async () => {
    const { calls } = stubCoreFetch({
      'GET /integrations/notify/instances': page([webhook]),
      'PUT /integrations/notify/instances/webhook-1': coreJson({ ...webhook, version: 5 }),
    });
    renderTab();
    const card = await screen.findByTestId('notify-webhook-1');
    fireEvent.change(within(card).getByLabelText('URL'), {
      target: { value: 'https://hooks.example/new' },
    });
    fireEvent.change(within(card).getByLabelText('Bearer token'), { target: { value: 'tok-1' } });
    fireEvent.click(within(card).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(calls.some((c) => c.method === 'PUT')).toBe(true));
    const put = calls.find((c) => c.method === 'PUT')!.body as Record<string, unknown>;
    expect(put.version).toBe(4);
    expect(put.settings).toEqual({ url: 'https://hooks.example/new' });
    expect(put.secrets).toEqual({ token: 'tok-1' });
  });

  it('Clear on a saved secret sends settings.secret = null', async () => {
    const { calls } = stubCoreFetch({
      'GET /integrations/notify/instances': page([webhook]),
      'PUT /integrations/notify/instances/webhook-1': coreJson(webhook),
    });
    renderTab();
    const card = await screen.findByTestId('notify-webhook-1');
    fireEvent.click(within(card).getByRole('button', { name: 'Clear' }));
    fireEvent.click(within(card).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(calls.some((c) => c.method === 'PUT')).toBe(true));
    const put = calls.find((c) => c.method === 'PUT')!.body as {
      settings: Record<string, unknown>;
    };
    expect(put.settings.secret).toBeNull();
    expect(put).not.toHaveProperty('secrets');
  });

  it('Add webhook creates the next webhook-<n>, disabled, with the typed URL', async () => {
    const { calls } = stubCoreFetch({
      'GET /integrations/notify/instances': page([webhook]),
      'POST /integrations/notify/instances': (c) =>
        coreJson(
          {
            ...webhook,
            ...(c.body as object),
            secrets_set: { secret: false, token: false },
            version: 1,
          },
          201
        ),
    });
    renderTab();
    await screen.findByTestId('notify-webhook-1');
    fireEvent.change(screen.getByLabelText('New webhook URL'), {
      target: { value: 'https://hooks.example/two' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Add webhook' }));
    expect(await screen.findByTestId('notify-webhook-2')).toBeInTheDocument();
    const post = calls.find((c) => c.method === 'POST')!.body as Record<string, unknown>;
    expect(post).toMatchObject({
      id: 'webhook-2',
      adapter: 'core.webhook',
      enabled: false,
      settings: { url: 'https://hooks.example/two' },
    });
  });

  it('nextWebhookId fills the first gap', () => {
    expect(nextWebhookId([{ ...webhook, id: 'webhook-2' }])).toBe('webhook-1');
    expect(nextWebhookId([webhook, { ...webhook, id: 'webhook-2' }])).toBe('webhook-3');
  });
});
