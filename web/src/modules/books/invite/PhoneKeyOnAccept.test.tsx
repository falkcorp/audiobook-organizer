// file: web/src/modules/books/invite/PhoneKeyOnAccept.test.tsx
// guid: 168fbe44-0280-44e7-a6bd-d49f28ff817c

// The guest phone-key claim on the shell's invite page (F4-08 B10s contract): books' inviteAccepted
// component, which the shell shows once core's accept has succeeded, POSTs
// /api/v1/auth/phone-key/claim once, same origin, with credentials, no body and no query. The
// secret is shown once, held in state only, and a failed claim shows nothing. That the claim
// follows the accept, and never runs for a failed accept, is the shell's InvitePage's contract
// (core/web/packages/shell/test/auth.flow.test.tsx: the component is mounted only after it).

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { renderWithProviders } from '../../../test/renderWithProviders';
import { coreJson, coreProblem, stubCoreFetch, type CoreHandler } from '../../../test/coreFetch';
import { PHONE_KEY_CLAIM_PATH, parsePhoneApp } from '../../../services/phoneKeyClaim';
import { PhoneKeyOnAccept } from './PhoneKeyOnAccept';
import { booksModule } from '../module';

const CLAIM = `POST ${PHONE_KEY_CLAIM_PATH}`;

const ISSUED = {
  status: 'issued',
  client_id: 'batcave.access',
  client_secret: 'batcave-secret-value',
  id_header: 'CF-Access-Client-Id',
  secret_header: 'CF-Access-Client-Secret',
};

function serve(claim: CoreHandler | Response | (() => Response)) {
  return stubCoreFetch({ [CLAIM]: claim });
}

function mount() {
  const hold = vi.fn();
  const view = renderWithProviders(<PhoneKeyOnAccept username="alfred" holdContinue={hold} />);
  return { hold, view };
}

const claimCalls = (calls: { path: string }[]) => calls.filter((c) => c.path === PHONE_KEY_CLAIM_PATH);

beforeEach(() => window.history.replaceState(null, '', '/'));
afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('books phone-key claim after an invite is accepted', () => {
  it('is the books module inviteAccepted contribution', () => {
    expect(booksModule.inviteAccepted).toBe(PhoneKeyOnAccept);
  });

  it('claims once, same origin with credentials and no body, shows the secret once, and holds Continue until then', async () => {
    const { calls, fetchMock } = serve(() => coreJson({ phone_app: ISSUED }));
    const { hold } = mount();

    expect(await screen.findByTestId('phone-app-client-id')).toHaveTextContent('batcave.access');
    expect(screen.getByTestId('phone-app-client-secret')).toHaveTextContent('batcave-secret-value');
    expect(screen.getByText('CF-Access-Client-Id')).toBeInTheDocument();
    expect(screen.getByText('CF-Access-Client-Secret')).toBeInTheDocument();
    expect(screen.getByText(/will not be shown again/i)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Copy client ID' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Copy client secret' })).toBeInTheDocument();
    expect(hold.mock.calls).toEqual([[true], [false]]);

    expect(claimCalls(calls)).toHaveLength(1);
    expect(claimCalls(calls)[0]).toMatchObject({ method: 'POST', body: null });
    const claimFetch = fetchMock.mock.calls.find(([input]) => String(input) === PHONE_KEY_CLAIM_PATH);
    expect(claimFetch?.[1]).toMatchObject({ method: 'POST', credentials: 'same-origin' });
    expect(claimFetch?.[1]?.body).toBeUndefined();
  });

  it('copies the secret to the clipboard on request', async () => {
    serve(() => coreJson({ phone_app: ISSUED }));
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, 'writeText');
    mount();
    await user.click(await screen.findByRole('button', { name: 'Copy client secret' }));
    expect(writeText).toHaveBeenCalledWith('batcave-secret-value');
  });

  it('parses both envelopes: the bare object and RespondWithOK wrapping it in data', async () => {
    expect(parsePhoneApp({ phone_app: ISSUED })).toEqual(ISSUED);
    expect(parsePhoneApp({ data: { phone_app: ISSUED } })).toEqual(ISSUED);
    expect(parsePhoneApp({ data: { nothing: true } })).toBeNull();
    expect(parsePhoneApp(null)).toBeNull();
    expect(parsePhoneApp({ phone_app: { status: 'issued', client_id: 'half-a-key' } })).toBeNull();

    serve(() => coreJson({ data: { phone_app: ISSUED } }));
    mount();
    expect(await screen.findByTestId('phone-app-client-secret')).toHaveTextContent('batcave-secret-value');
  });

  it('shows the message and the reissue instruction when the key is unavailable', async () => {
    serve(() => coreJson({ phone_app: { status: 'unavailable', message: 'The key service is not set up.' } }));
    mount();
    expect(await screen.findByText(/the key service is not set up/i)).toBeInTheDocument();
    expect(screen.getByText(/ask the administrator to reissue your phone-app key/i)).toBeInTheDocument();
    expect(screen.queryByTestId('phone-app-client-secret')).not.toBeInTheDocument();
  });

  it('shows nothing on 404 PHONE_KEY_CLAIM_REFUSED (a link-only invite) and releases Continue', async () => {
    const { calls } = serve(() => coreProblem(404, 'PHONE_KEY_CLAIM_REFUSED', 'no key for this invite'));
    const { hold, view } = mount();
    await waitFor(() => expect(hold).toHaveBeenLastCalledWith(false));
    expect(claimCalls(calls)).toHaveLength(1);
    expect(view.container.textContent).toBe('');
  });

  it.each([
    ['401', () => coreProblem(401, 'unauthorized', 'sign in')],
    ['403', () => coreProblem(403, 'forbidden', 'no')],
    ['429', () => coreProblem(429, 'rate_limited', 'slow down')],
    ['500', () => coreProblem(500, 'internal', 'boom')],
    ['a network error', () => Promise.reject(new TypeError('Failed to fetch')) as unknown as Response],
    ['a body that is not JSON', () => new Response('<html>', { status: 200 })],
  ])('a failed claim (%s) shows nothing, releases Continue and is not retried', async (_name, answer) => {
    const { calls } = serve(answer as () => Response);
    const { hold, view } = mount();
    await waitFor(() => expect(hold).toHaveBeenLastCalledWith(false));
    expect(claimCalls(calls)).toHaveLength(1);
    expect(view.container.textContent).toBe('');
  });

  it('writes nothing to web storage, the URL or the console', async () => {
    const local = vi.spyOn(Storage.prototype, 'setItem');
    const logs = [vi.spyOn(console, 'log'), vi.spyOn(console, 'info'), vi.spyOn(console, 'warn'), vi.spyOn(console, 'error')];
    const { fetchMock } = serve(() => coreJson({ phone_app: ISSUED }));
    mount();
    await screen.findByTestId('phone-app-client-secret');
    expect(local).not.toHaveBeenCalled();
    for (const spy of logs) {
      expect(spy.mock.calls.flat().map(String).join(' ')).not.toContain('batcave-secret-value');
    }
    expect(window.location.href).not.toContain('batcave-secret-value');
    for (const [input] of fetchMock.mock.calls) {
      expect(String(input instanceof Request ? input.url : input)).not.toContain('batcave-secret-value');
    }
  });

  it('drops the secret from the screen when the page unmounts', async () => {
    serve(() => coreJson({ phone_app: ISSUED }));
    const { view } = mount();
    await screen.findByTestId('phone-app-client-secret');
    view.unmount();
    expect(document.body.textContent).not.toContain('batcave-secret-value');
  });
});
