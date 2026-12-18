// file: web/src/components/ServerShutdown.test.tsx
// guid: 1755fd4f-dac4-437d-94d7-ad7d7ae6ed9c

// The post-shutdown reconnect poll runs before any session is trusted. When the
// Cloudflare Access session expired during the restart, /health is
// answered with a login page. The poll must reload (to reach the sign-in page)
// rather than count another failed attempt behind the reconnect overlay forever.

import { act, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ServerShutdown } from './ServerShutdown';
import { loginPageResponse } from '../test/loginRedirect';
import { FakeRealtime, RealtimeProvider } from '@mediacore/shell/testing';

let stream: FakeRealtime;

function appFetch(other: (url: string) => Response | Promise<Response>) {
  return vi.fn(other);
}

async function announceShutdown() {
  vi.useFakeTimers();
  await act(async () => {
    stream.close('shutdown');
    await vi.advanceTimersByTimeAsync(0);
  });
}

beforeEach(() => {
  stream = new FakeRealtime();
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('ServerShutdown reconnect poll', () => {
  it('reloads the page when the health poll is answered with a login page', async () => {
    const reload = vi.fn();
    const realLocation = window.location;
    Object.defineProperty(window, 'location', {
      configurable: true,
      value: { ...realLocation, reload },
    });
    try {
      const fetchMock = appFetch((url) => {
        if (url === '/health') return loginPageResponse();
        return new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } });
      });
      vi.stubGlobal('fetch', fetchMock);

      render(<RealtimeProvider source={stream}><ServerShutdown watch /></RealtimeProvider>);

      await announceShutdown();
      await act(async () => {
        await vi.advanceTimersByTimeAsync(5100);
      });

      expect(fetchMock).toHaveBeenCalledWith('/health', expect.anything());
      expect(reload).toHaveBeenCalledTimes(1);
      expect(screen.queryByText('Attempt 1')).not.toBeInTheDocument();
    } finally {
      Object.defineProperty(window, 'location', { configurable: true, value: realLocation });
    }
  });

  it('keeps counting attempts, without reloading, while the server is unreachable', async () => {
    const reload = vi.fn();
    const realLocation = window.location;
    Object.defineProperty(window, 'location', {
      configurable: true,
      value: { ...realLocation, reload },
    });
    try {
      const fetchMock = appFetch((url) => {
        if (url === '/health') throw new TypeError('network unavailable');
        return new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } });
      });
      vi.stubGlobal('fetch', fetchMock);

      render(<RealtimeProvider source={stream}><ServerShutdown watch /></RealtimeProvider>);

      await announceShutdown();
      await act(async () => {
        await vi.advanceTimersByTimeAsync(5100);
      });

      expect(screen.getByText('Attempt 1')).toBeInTheDocument();
      expect(reload).not.toHaveBeenCalled();
    } finally {
      Object.defineProperty(window, 'location', { configurable: true, value: realLocation });
    }
  });
});
