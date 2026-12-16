// file: web/src/modules/books/pages/setupSignInRequired.test.tsx
// guid: d3642724-31d4-4ea6-b5a1-92a4e4b01435

// SEC5-8 in the first-run wizard: under auth-off core refuses POST /tools/:name/install, so the
// Tools step says "Turn on sign-in to do this" and Complete Setup saves the setup but installs
// nothing and tells the user why; a refusal that arrives with the setting unknown maps to the
// same message instead of a raw 403.
//
// Ported at F9-03 from components/wizard/wizardSignInRequired.test.tsx (ABO's WelcomeWizard,
// deleted): the wizard is now the shell's SetupWizard over the books module's setup steps.

import { screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as api from '../../../services/api';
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
const authState = vi.hoisted(() => ({
  value: null as { initialized: boolean; authEnabled: boolean | null } | null,
}));
vi.mock('../../../contexts/AuthContext', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../../contexts/AuthContext')>()),
  useOptionalAuth: () => authState.value,
}));
vi.mock('../../../components/toast/ToastProvider', () => ({
  useToast: () => ({ toast: toastSpy }),
  ToastProvider: ({ children }: { children: React.ReactNode }) => children,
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

const NOTICE = /Turn on sign-in to do this/;

beforeEach(() => {
  vi.clearAllMocks();
  localStorage.clear();
  vi.mocked(api.getConfig).mockResolvedValue({ root_dir: '', setup_complete: false } as never);
  vi.mocked(api.getAppVersion).mockResolvedValue('0.0.0-test');
  vi.mocked(api.updateConfig).mockResolvedValue({} as never);
  vi.mocked(api.installTool).mockResolvedValue({ path: '/tools/x', version: '1' });
});
afterEach(() => {
  unmountShellWizard();
  localStorage.clear();
});

async function toTools() {
  await bootShellWizard([booksModule]);
  await toToolsStep();
}
async function finish() {
  await toLastStep();
  await completeSetup();
}
const wizardClosed = () => waitFor(() => expect(screen.queryByText(WIZARD_TITLE)).toBeNull());

describe('shell setup wizard with books, under auth-off', () => {
  it('shows the notice on the Tools step, saves the setup, installs nothing', async () => {
    authState.value = { initialized: true, authEnabled: false };
    await toTools();
    expect(screen.getByText(NOTICE)).toBeInTheDocument();
    await finish();
    await wizardClosed();
    expect(vi.mocked(api.updateConfig)).toHaveBeenCalledTimes(1);
    expect(vi.mocked(api.installTool)).not.toHaveBeenCalled();
    await waitFor(() =>
      expect(toastSpy).toHaveBeenCalledWith(expect.stringMatching(NOTICE), 'warning')
    );
  });

  it('with auth on there is no notice and the install runs', async () => {
    authState.value = { initialized: true, authEnabled: true };
    await toTools();
    expect(screen.queryByText(NOTICE)).toBeNull();
    await finish();
    await wizardClosed();
    await waitFor(() => expect(vi.mocked(api.installTool)).toHaveBeenCalledTimes(2));
  });

  it('maps an interactive_required refusal with the setting unknown to the message, not a raw 403', async () => {
    authState.value = { initialized: true, authEnabled: null };
    vi.mocked(api.installTool).mockRejectedValue(
      new api.ApiError('raw 403 text', 403, { code: 'interactive_required' })
    );
    await toTools();
    await finish();
    await wizardClosed();
    await waitFor(() =>
      expect(toastSpy).toHaveBeenCalledWith(expect.stringMatching(NOTICE), 'warning')
    );
    expect(toastSpy.mock.calls.some((c) => /raw 403/.test(String(c[0])))).toBe(false);
  });
});
