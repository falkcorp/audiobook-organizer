// file: web/src/test/shellSetupWizard.ts
// guid: cc67ed15-fc11-4807-bc8d-95d79673c584

// The first-run wizard as a user meets it since F9-03: createShell with the books module, whose
// setup check says setup is still needed, so the shell's SetupGate opens its SetupWizard over
// books' steps. The shell's wizard is not a public export, so the tests boot the real shell
// (the same call main.tsx makes) rather than render the wizard alone.
//
// A test file using this mocks services/api's getConfig to answer a config with no root_dir and
// no setup_complete (books' isRequired), and its own step dependencies, as the tests need.

import { act, fireEvent, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { vi } from 'vitest';
import { createShell, type ModuleUI } from '@mediacore/shell';
import { serverModulesFor } from '@mediacore/shell/testing';
import { SHELL_APP_ID } from '../shellAppId';

function json(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  });
}

function pathOf(input: RequestInfo | URL): string {
  const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
  return new URL(url, 'http://localhost').pathname;
}

let unmount: (() => void) | null = null;

/** The title the shell's wizard dialog carries while it is open. */
export const WIZARD_TITLE = 'Welcome to Audiobook Organizer';

/**
 * Boots the shell with `modules` and waits for the wizard's first step. The server answers only
 * what the shell needs to draw its layout (auth off, the module list); every other request fails,
 * as one to a server that is not there would.
 */
export async function bootShellWizard(modules: readonly ModuleUI[]): Promise<void> {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const path = pathOf(input);
      if (path === '/api/core/v1/auth/status') return json({ setup_required: false, auth_disabled: true });
      if (path === '/api/core/v1/modules') return json(serverModulesFor(SHELL_APP_ID, modules));
      throw new Error(`no network in this test: ${path}`);
    })
  );
  window.history.replaceState(null, '', '/');
  const el = document.createElement('div');
  document.body.appendChild(el);
  const shell = createShell({ app: { id: SHELL_APP_ID, displayName: 'Audiobook Organizer' }, modules });
  act(() => shell.mount(el));
  unmount = () => {
    act(() => shell.unmount());
    el.remove();
  };
  await screen.findByText(WIZARD_TITLE);
}

/** Unmounts the booted shell; call from afterEach. */
export function unmountShellWizard(): void {
  unmount?.();
  unmount = null;
  vi.unstubAllGlobals();
}

const next = () => screen.getByRole('button', { name: /^next$/i });

/** Types a library path and moves to the Tools step. */
export async function toToolsStep(): Promise<void> {
  const field = await screen.findByLabelText('Library Path');
  fireEvent.change(field, { target: { value: '/home/tester' } });
  fireEvent.click(next());
  await screen.findByText('Set up AI & fingerprinting tools');
}

/** From the Tools step (or past it, after Skip) to the last step. */
export async function toLastStep(): Promise<void> {
  if (!screen.queryByLabelText(/OpenAI API Key/i)) fireEvent.click(next());
  await screen.findByLabelText(/OpenAI API Key/i);
  fireEvent.click(next());
  await screen.findByText(/iTunes/i, { selector: 'h6' });
  fireEvent.click(next());
  await screen.findByText('Add Import Folders');
}

/** Presses the wizard's Complete Setup. */
export async function completeSetup(): Promise<void> {
  await userEvent.setup().click(screen.getByRole('button', { name: 'Complete Setup' }));
}
