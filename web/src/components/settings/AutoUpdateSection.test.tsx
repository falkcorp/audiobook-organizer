// file: web/src/components/settings/AutoUpdateSection.test.tsx
// guid: 75108785-6b7a-430d-afa8-cdfc9c04fd45

// The Settings update panel on core's updater (/api/core/v1/updater*, F8-04b): status,
// a check that enqueues a task and re-reads the status, an apply that enqueues the install,
// and the refusals that come back before a task exists.

import type { SetStateAction } from 'react';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';

import { AutoUpdateSection } from './AutoUpdateSection';
import {
  UpdaterRequestError,
  type UpdaterClient,
  type UpdaterStatus,
} from '../../services/coreUpdater';
import type { SettingsState } from '../../modules/books/pages/settingsState';

vi.mock('../../contexts/AuthContext', () => ({
  useOptionalAuth: () => ({ initialized: true, authEnabled: true }),
}));

const settings = {
  autoUpdateEnabled: false,
  autoUpdateChannel: 'stable',
  autoUpdateCheckMinutes: 60,
};

const status = (over: Partial<UpdaterStatus> = {}): UpdaterStatus => ({
  mode: 'check',
  channel: 'stable',
  current: 'v1.0.0',
  available: false,
  last_checked: '2026-12-13T00:00:00Z',
  ...over,
});

function client(over: Partial<UpdaterClient> = {}): UpdaterClient {
  return {
    status: vi.fn().mockResolvedValue(status()),
    check: vi.fn().mockResolvedValue({ task_id: 'run-check' }),
    apply: vi.fn().mockResolvedValue({ task_id: 'run-apply' }),
    rollback: vi.fn().mockResolvedValue({ task_id: 'run-rollback' }),
    ...over,
  };
}

const refusal = (status: number, code: string, detail: string) =>
  new UpdaterRequestError({
    operation: 'apply',
    status,
    code,
    detail,
    requestId: 'r1',
    retryAfterMs: null,
  });

describe('AutoUpdateSection', () => {
  it('shows the running version from GET /api/core/v1/updater', async () => {
    render(
      <AutoUpdateSection settings={settings} setSettings={vi.fn()} client={client()} pollMs={0} />
    );
    expect(await screen.findByText('v1.0.0')).toBeInTheDocument();
  });

  it('offers the three release tracks and saves the chosen one', async () => {
    let next: SettingsState | undefined;
    const setSettings = vi.fn((update: SetStateAction<SettingsState>) => {
      next = typeof update === 'function' ? update(settings as SettingsState) : update;
    });
    const user = userEvent.setup();
    render(
      <AutoUpdateSection
        settings={settings}
        setSettings={setSettings}
        client={client()}
        pollMs={0}
      />
    );
    await user.click(screen.getByRole('combobox', { name: 'Update channel' }));
    expect(screen.getAllByRole('option').map((o) => o.textContent)).toEqual([
      'Stable',
      'Nightly',
      'Bleeding edge',
    ]);
    await user.click(screen.getByRole('option', { name: 'Nightly' }));
    expect(next?.autoUpdateChannel).toBe('nightly');
  });

  it.each(['develop', 'prerelease', 'bleeding-edge'])('shows %s as Bleeding edge', (name) => {
    render(
      <AutoUpdateSection
        settings={{ ...settings, autoUpdateChannel: name }}
        setSettings={vi.fn()}
        client={client()}
        pollMs={0}
      />
    );
    expect(screen.getByRole('combobox', { name: 'Update channel' })).toHaveTextContent(
      'Bleeding edge'
    );
  });

  it('enqueues a check and re-reads the status until the check lands', async () => {
    const statusFn = vi
      .fn()
      .mockResolvedValueOnce(status())
      .mockResolvedValueOnce(status())
      .mockResolvedValue(
        status({ latest: 'v1.1.0', available: true, last_checked: '2026-12-13T01:00:00Z' })
      );
    const c = client({ status: statusFn });
    const user = userEvent.setup();
    render(<AutoUpdateSection settings={settings} setSettings={vi.fn()} client={c} pollMs={0} />);
    await screen.findByText('v1.0.0');
    await user.click(screen.getByRole('button', { name: /check now/i }));
    expect(await screen.findByText(/Update available: v1.1.0/)).toBeInTheDocument();
    expect(c.check).toHaveBeenCalledTimes(1);
    expect(screen.getByRole('button', { name: /update now/i })).toBeEnabled();
  });

  it('stops polling a check when the panel unmounts', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const statusFn = vi.fn().mockResolvedValue(status());
      const c = client({ status: statusFn });
      const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
      const { unmount } = render(
        <AutoUpdateSection settings={settings} setSettings={vi.fn()} client={c} pollMs={60_000} />
      );
      await screen.findByText('v1.0.0');
      await user.click(screen.getByRole('button', { name: /check now/i }));
      await waitFor(() => expect(c.check).toHaveBeenCalledTimes(1));
      const reads = statusFn.mock.calls.length;
      unmount();
      await vi.advanceTimersByTimeAsync(60_000 * 30);
      expect(statusFn).toHaveBeenCalledTimes(reads);
    } finally {
      vi.useRealTimers();
    }
  });

  it('applies the release the last check offered and says the server restarts', async () => {
    const c = client({
      status: vi.fn().mockResolvedValue(status({ latest: 'v1.1.0', available: true })),
    });
    const user = userEvent.setup();
    render(<AutoUpdateSection settings={settings} setSettings={vi.fn()} client={c} pollMs={0} />);
    await user.click(await screen.findByRole('button', { name: /update now/i }));
    await user.click(await screen.findByRole('button', { name: /update and restart/i }));
    expect(c.apply).toHaveBeenCalledWith(undefined);
    expect(await screen.findByText(/Update started/)).toBeInTheDocument();
    // The confirm dialog hides the page while it closes; then the button is a disabled one.
    await waitFor(() => expect(screen.getByRole('button', { name: /update now/i })).toBeDisabled());
  });

  it('a 409 binary_not_writable shows that the deploy tooling installs updates, not a raw error', async () => {
    const c = client({
      status: vi.fn().mockResolvedValue(status({ latest: 'v1.1.0', available: true })),
      apply: vi
        .fn()
        .mockRejectedValue(
          refusal(
            409,
            'binary_not_writable',
            'this process cannot write the directory its binary is in'
          )
        ),
    });
    const user = userEvent.setup();
    render(<AutoUpdateSection settings={settings} setSettings={vi.fn()} client={c} pollMs={0} />);
    await user.click(await screen.findByRole('button', { name: /update now/i }));
    await user.click(await screen.findByRole('button', { name: /update and restart/i }));
    expect(await screen.findByText(/cannot replace its own binary/)).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByRole('button', { name: /update now/i })).toBeNull());
    expect(screen.queryByText(/Update started/)).toBeNull();
  });

  it('a status that already says binary_not_writable offers no apply', async () => {
    const c = client({
      status: vi
        .fn()
        .mockResolvedValue(
          status({ latest: 'v1.1.0', available: true, disabled_reason: 'binary_not_writable' })
        ),
    });
    render(<AutoUpdateSection settings={settings} setSettings={vi.fn()} client={c} pollMs={0} />);
    expect(await screen.findByText(/cannot replace its own binary/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /update now/i })).toBeNull();
  });

  it('an updater that is off says so and offers neither check nor apply', async () => {
    const c = client({
      status: vi.fn().mockResolvedValue(status({ mode: 'off', disabled_reason: 'off' })),
    });
    render(<AutoUpdateSection settings={settings} setSettings={vi.fn()} client={c} pollMs={0} />);
    expect(await screen.findByText(/The updater is off/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /check now/i })).toBeDisabled();
    expect(screen.queryByRole('button', { name: /update now/i })).toBeNull();
  });

  it('another refusal shows the server detail', async () => {
    const c = client({
      status: vi.fn().mockResolvedValue(status({ latest: 'v1.1.0', available: true })),
      apply: vi
        .fn()
        .mockRejectedValue(
          refusal(409, 'not_newer', 'that release is not newer than the running version')
        ),
    });
    const user = userEvent.setup();
    render(<AutoUpdateSection settings={settings} setSettings={vi.fn()} client={c} pollMs={0} />);
    await user.click(await screen.findByRole('button', { name: /update now/i }));
    await user.click(await screen.findByRole('button', { name: /update and restart/i }));
    expect(
      await screen.findByText('that release is not newer than the running version')
    ).toBeInTheDocument();
  });
});
