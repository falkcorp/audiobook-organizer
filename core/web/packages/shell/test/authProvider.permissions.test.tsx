// file: core/web/packages/shell/test/authProvider.permissions.test.tsx
// version: 0.1.0
// guid: 5b0e7c2a-9d41-4f86-a3c7-1e2f8d6b9a04
// last-edited: 2026-11-28

// AuthProvider reads GET /me's permissions as the shell's Permission list: null
// (the schema allows it; core's handler sends []) is no grants, and an entry
// without the "<ns>:<rest>" shape, which covers() could match to nothing, is
// dropped rather than cast through.

import { describe, expect, it } from 'vitest';
import { render, screen } from '@testing-library/react';
import { AuthProvider, useAuth } from '../src/auth';
import { createShellClient } from '../src/api/client';

function client(permissions: unknown) {
  return createShellClient({
    buildId: 'test',
    shell: true,
    baseUrl: 'http://192.0.2.1',
    fetch: async (input, init) => {
      const path = new URL((input instanceof Request ? input : new Request(input, init)).url).pathname;
      if (path === '/api/core/v1/auth/status') return Response.json({ has_users: true, auth_disabled: false, setup_required: false });
      if (path === '/api/core/v1/me') {
        return Response.json({
          user: { id: 'u1', username: 'alfred', has_password: true, email_verified: false, roles: null, status: 'active' },
          permissions,
          method: 'session',
          owner_verified: false,
        });
      }
      throw new Error(`unexpected ${path}`);
    },
  });
}

function Probe() {
  const auth = useAuth();
  return <output data-testid="auth">{JSON.stringify({ status: auth.status, permissions: auth.permissions })}</output>;
}

async function signedIn(permissions: unknown) {
  render(
    <AuthProvider client={client(permissions)}>
      <Probe />
    </AuthProvider>,
  );
  const out = await screen.findByText(/"status":"authenticated"/);
  return JSON.parse(out.textContent ?? '{}') as { permissions: string[] };
}

describe('AuthProvider permissions from GET /me', () => {
  it('reads null as no grants', async () => {
    expect((await signedIn(null)).permissions).toEqual([]);
  });

  it('keeps every well-formed permission, in order', async () => {
    expect((await signedIn(['core:self', 'batcave:read'])).permissions).toEqual(['core:self', 'batcave:read']);
  });

  it('drops an entry that names no namespace, which could grant nothing', async () => {
    expect((await signedIn(['core:self', 'admin', ':read', 'core:'])).permissions).toEqual(['core:self']);
  });
});
