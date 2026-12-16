// file: web/src/modules/books/pages/setupToolInstall.test.tsx
// guid: 6392197c-4e79-4c88-ac23-9f8c9f684c05

// The wizard's Tools step offers "Install recommended tools" (fpcalc and Ollama, through
// POST /api/v1/tools/:name/install). Complete Setup used to ignore the choice, so picking it
// installed nothing. It now installs after the setup itself is saved, in the background, and
// says how it went in a toast.
//
// Ported at F9-03 from components/wizard/wizardToolInstall.test.tsx (ABO's WelcomeWizard, deleted):
// the wizard is now the shell's SetupWizard over the books module's setup steps, opened by the
// shell's SetupGate. "The wizard is done" is the shell closing its dialog.

import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as api from '../../../services/api';
import { STORAGE_KEYS } from '../../../lib/storageKeys';
import { booksModule } from '../module';
import {
  WIZARD_TITLE,
  bootShellWizard,
  completeSetup,
  toLastStep,
  toToolsStep,
  unmountShellWizard,
} from '../../../test/shellSetupWizard';

const toastSpy = vi.hoisted(() => vi.fn());
vi.mock('../../../components/toast/ToastProvider', () => ({
  useToast: () => ({ toast: toastSpy }),
  ToastProvider: ({ children }: { children: React.ReactNode }) => children,
}));
// Sign-in on, as the server reports it: the SEC5-8 auth-off path is setupSignInRequired.test.tsx's.
vi.mock('../../../contexts/AuthContext', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../../contexts/AuthContext')>()),
  useOptionalAuth: () => ({ initialized: true, authEnabled: true }),
}));
vi.mock('../../../components/tools/ToolsPanel', () => ({
  ToolsPanel: () => <div data-testid="tools-panel" />,
}));
vi.mock('../../../components/common/ServerFileBrowser', () => ({ ServerFileBrowser: () => null }));
vi.mock('../../../services/api', async () => ({
  ...(await vi.importActual<typeof api>('../../../services/api')),
  getConfig: vi.fn(),
  getAppVersion: vi.fn(),
  updateConfig: vi.fn(),
  addImportPath: vi.fn(),
  installTool: vi.fn(),
}));

beforeEach(() => {
  vi.clearAllMocks();
  localStorage.clear();
  vi.mocked(api.getConfig).mockResolvedValue({ root_dir: '', setup_complete: false } as never);
  vi.mocked(api.getAppVersion).mockResolvedValue('0.0.0-test');
  vi.mocked(api.updateConfig).mockResolvedValue({} as never);
  vi.mocked(api.addImportPath).mockResolvedValue({} as never);
  vi.mocked(api.installTool).mockResolvedValue({ path: '/tools/x', version: '1' });
});
afterEach(() => {
  unmountShellWizard();
  localStorage.clear();
  vi.restoreAllMocks();
});

// Walks the wizard to its last step. `onTools` runs on the Tools step before moving on.
async function walkToComplete(onTools?: () => Promise<void> | void) {
  await bootShellWizard([booksModule]);
  await toToolsStep();
  await onTools?.();
  await toLastStep();
}
const wizardClosed = () => waitFor(() => expect(screen.queryByText(WIZARD_TITLE)).toBeNull());
const installed = () => vi.mocked(api.installTool).mock.calls.map((c) => c[0]);

describe('shell setup wizard with books: Install recommended tools', () => {
  it('installs fpcalc then Ollama after the setup is saved and the wizard is done, and says so', async () => {
    await walkToComplete();
    await completeSetup();
    await wizardClosed();
    await waitFor(() => expect(installed()).toEqual(['fpcalc', 'ollama']));
    // the install comes after the config save
    const saveOrder = vi.mocked(api.updateConfig).mock.invocationCallOrder[0];
    const installOrder = vi.mocked(api.installTool).mock.invocationCallOrder[0];
    expect(saveOrder).toBeLessThan(installOrder);
    expect(localStorage.getItem(STORAGE_KEYS.WELCOME_WIZARD_COMPLETED)).toBe('true');
    await waitFor(() =>
      expect(toastSpy).toHaveBeenLastCalledWith('Recommended tools are installed.', 'success')
    );
    expect(toastSpy).toHaveBeenCalledWith(
      expect.stringMatching(/Installing recommended tools/),
      'info'
    );
  });

  it('counts a tool that is already installed (409) as installed', async () => {
    vi.mocked(api.installTool).mockImplementation(() =>
      Promise.reject(new api.ApiError('already installed', 409))
    );
    await walkToComplete();
    await completeSetup();
    await wizardClosed();
    await waitFor(() => expect(installed()).toEqual(['fpcalc', 'ollama']));
    await waitFor(() =>
      expect(toastSpy).toHaveBeenLastCalledWith('Recommended tools are installed.', 'success')
    );
  });

  it('names the tool that failed, still tries the other, and still completes the setup', async () => {
    vi.mocked(api.installTool).mockImplementation((name: string) =>
      name === 'ollama'
        ? Promise.reject(new api.ApiError('download failed: connection reset', 502))
        : Promise.resolve({ path: '/tools/fpcalc', version: '1.5.1' })
    );
    await walkToComplete();
    await completeSetup();
    await wizardClosed();
    await waitFor(() => expect(installed()).toEqual(['fpcalc', 'ollama']));
    await waitFor(() =>
      expect(toastSpy).toHaveBeenLastCalledWith(expect.stringContaining('ollama'), 'error')
    );
    const message = toastSpy.mock.calls.at(-1)![0] as string;
    expect(message).toContain('download failed: connection reset');
    expect(message).toContain('Settings');
    expect(message).not.toContain('fpcalc');
    expect(localStorage.getItem(STORAGE_KEYS.WELCOME_WIZARD_COMPLETED)).toBe('true');
  });

  it('keeps going after the first tool fails, and names both when both fail', async () => {
    vi.mocked(api.installTool).mockImplementation((name: string) =>
      Promise.reject(new api.ApiError(`no mirror for ${name}`, 502))
    );
    await walkToComplete();
    await completeSetup();
    await wizardClosed();
    await waitFor(() => expect(installed()).toEqual(['fpcalc', 'ollama']));
    await waitFor(() =>
      expect(toastSpy).toHaveBeenLastCalledWith(expect.stringContaining('fpcalc'), 'error')
    );
    const message = toastSpy.mock.calls.at(-1)![0] as string;
    expect(message).toContain('no mirror for fpcalc');
    expect(message).toContain('ollama (no mirror for ollama)');
  });

  it('does not wait for a slow download before finishing the wizard', async () => {
    vi.mocked(api.installTool).mockImplementation(() => new Promise(() => {}));
    await walkToComplete();
    await completeSetup();
    await wizardClosed();
    expect(screen.queryByRole('button', { name: 'Saving...' })).toBeNull();
  });

  it('installs nothing for "Let me choose" (the panel installs one tool at a time)', async () => {
    await walkToComplete(async () => {
      await userEvent.setup().click(screen.getByLabelText('Let me choose'));
    });
    await completeSetup();
    await wizardClosed();
    expect(api.installTool).not.toHaveBeenCalled();
    expect(toastSpy).not.toHaveBeenCalled();
  });

  it('installs nothing after "Skip - I\'ll set this up later"', async () => {
    await walkToComplete(async () => {
      await userEvent.setup().click(screen.getByRole('button', { name: /Skip/ }));
    });
    await completeSetup();
    await wizardClosed();
    expect(api.installTool).not.toHaveBeenCalled();
    expect(toastSpy).not.toHaveBeenCalled();
  });

  it('installs nothing when the setup itself failed to save, and the wizard says why', async () => {
    vi.mocked(api.updateConfig).mockRejectedValueOnce(new Error('disk full'));
    await walkToComplete();
    await completeSetup();
    // The shell wizard shows the module's failure in place of ABO's alert, and stays open.
    expect(await screen.findByText(/disk full/)).toBeInTheDocument();
    expect(screen.getByText(WIZARD_TITLE)).toBeInTheDocument();
    expect(api.installTool).not.toHaveBeenCalled();
    expect(localStorage.getItem(STORAGE_KEYS.WELCOME_WIZARD_COMPLETED)).toBeNull();
  });
});
