// file: core/web/packages/shell/test/pages/setupGate.test.tsx
// guid: c93f6549-166b-468b-80d6-70699b92358c

// The first-run gate (07 §7.12): the signed-in layout asks each module's
// isRequired and shows the wizard only when one says yes.

import { fireEvent, screen, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { defineModule } from '../../src/defineModule';
import { SetupGate } from '../../src/app/setupWizard';
import { renderInShell } from '../../src/testing';

const base = {
  version: '0.1.0',
  pages: [],
  nav: [],
  settingsPanels: [],
  widgets: [],
  banners: [],
  topBarItems: [],
  userPage: [],
  activityPanes: [],
  permissions: [],
} as const;

function withSetup(id: string, isRequired: () => Promise<boolean>) {
  return defineModule({ ...base, id, displayName: id, setupSteps: ['only'] } as const, {
    routes: [],
    nav: [],
    settingsPanels: [],
    permissionsHints: { view: [] },
    setup: {
      isRequired,
      steps: [{ id: 'only', title: `${id} step`, lazy: async () => ({ default: () => <p>{id} body</p> }) }],
    },
  });
}

describe('SetupGate', () => {
  it('shows the wizard when a module still needs setup, and calls onComplete after Complete', async () => {
    const onComplete = vi.fn();
    renderInShell(<SetupGate onComplete={onComplete} />, {
      modules: [withSetup('arkham', async () => false), withSetup('gotham', async () => true)],
      permissions: [],
    });
    // The wizard walks every module's steps, in module ID order, once any module asks for it.
    expect(await screen.findByText('arkham body')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Next' }));
    expect(await screen.findByText('gotham body')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Complete Setup' }));
    await waitFor(() => expect(onComplete).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(screen.queryByText('gotham body')).not.toBeInTheDocument());
  });

  it('shows nothing when no module needs setup', async () => {
    const asked = vi.fn(async () => false);
    renderInShell(<SetupGate onComplete={vi.fn()} />, { modules: [withSetup('gotham', asked)], permissions: [] });
    await waitFor(() => expect(asked).toHaveBeenCalled());
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('treats a failed check as not needed, so a broken check never locks the user out', async () => {
    const err = vi.spyOn(console, 'error').mockImplementation(() => {});
    renderInShell(<SetupGate onComplete={vi.fn()} />, {
      modules: [withSetup('gotham', async () => Promise.reject(new Error('config unreadable')))],
      permissions: [],
    });
    await waitFor(() => expect(err).toHaveBeenCalledWith(expect.stringContaining("gotham's setup check failed: config unreadable")));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    err.mockRestore();
  });
});
