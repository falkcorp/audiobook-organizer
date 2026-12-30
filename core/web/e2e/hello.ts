// file: core/web/e2e/hello.ts
// guid: ba8fe161-1ceb-461e-93d3-af46ce47677b

// A hello server a spec owns: its own port, state directory and store, so the
// spec can set it up, restart it and stop it without touching the shared
// webServer of playwright.config.ts (which bundle.spec.ts and
// stale-build.spec.ts read anonymously).

import { type ChildProcess, spawn } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { createServer } from 'node:net';
import { networkInterfaces, tmpdir } from 'node:os';
import { join } from 'node:path';
import { type APIRequestContext, expect, type Page } from '@playwright/test';

const BIN = join(import.meta.dirname, '../../bin/hello');

export const ADMIN = { username: 'alfred', password: 'the-butler-did-not-do-it-1939' };

/** A free TCP port on every interface. */
async function freePort(): Promise<number> {
  return await new Promise((resolve, reject) => {
    const s = createServer();
    s.once('error', reject);
    s.listen(0, '0.0.0.0', () => {
      const a = s.address();
      s.close(() => (a !== null && typeof a === 'object' ? resolve(a.port) : reject(new Error('no port'))));
    });
  });
}

/**
 * This machine's own IPv4 address that is not loopback: a page served from it
 * over plain HTTP is not a secure context, which http://localhost always is.
 * It throws when there is none, because the tests that need it prove nothing
 * on loopback.
 */
export function lanAddress(): string {
  for (const addrs of Object.values(networkInterfaces())) {
    for (const a of addrs ?? []) if (a.family === 'IPv4' && !a.internal) return a.address;
  }
  throw new Error('no non-loopback IPv4 address: tabs.spec.ts cannot leave the secure context');
}

export class Hello {
  private child: ChildProcess | null = null;
  private log = '';
  private readonly dir = mkdtempSync(join(tmpdir(), 'hello-e2e-'));

  private constructor(
    readonly port: number,
    readonly host: string,
    private readonly env: Record<string, string>,
  ) {}

  /** Starts a server with an empty store. `env` adds HELLO_* settings. */
  static async start(opts: { host?: string; env?: Record<string, string> } = {}): Promise<Hello> {
    const h = new Hello(await freePort(), opts.host ?? 'localhost', opts.env ?? {});
    await h.up();
    return h;
  }

  get url(): string {
    return `http://${this.host}:${this.port}`;
  }

  /** Starts the process over the same port and store, and waits until it is live. */
  async up(): Promise<void> {
    if (this.child) throw new Error('hello is already running');
    const child = spawn(BIN, [], {
      env: {
        ...process.env,
        HELLO_CORE_PATHS_STATE_DIR: join(this.dir, 'state'),
        HELLO_CORE_STORAGE_PATH: join(this.dir, 'db'),
        HELLO_CORE_HTTP_LISTEN: `0.0.0.0:${this.port}`,
        // Every test of a spec signs in from one address; the default budget
        // (a burst of 20 anonymous requests) answers 429 after a few.
        HELLO_CORE_HTTP_RATE_LIMIT_PER_MINUTE: '6000',
        HELLO_CORE_HTTP_RATE_LIMIT_BURST: '1000',
        ...this.env,
      },
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    this.child = child;
    let failed: string | null = null;
    child.once('error', (e) => (failed = e.message));
    for (const s of [child.stdout, child.stderr]) s.on('data', (b: Buffer) => (this.log += b.toString()));
    const deadline = Date.now() + 30_000;
    for (;;) {
      if (failed !== null || child.exitCode !== null) throw new Error(`hello did not start (${failed ?? `exit ${child.exitCode}`}):\n${this.log}`);
      const live = await fetch(`${this.url}/livez`).then((r) => r.ok, () => false);
      if (live) return;
      if (Date.now() > deadline) throw new Error(`hello is not live after 30 s:\n${this.log}`);
      await new Promise((r) => setTimeout(r, 100));
    }
  }

  /** Stops the process the way an operator does (SIGTERM) and waits for it to exit. */
  async down(): Promise<void> {
    const child = this.child;
    this.child = null;
    if (!child || child.exitCode !== null || child.signalCode !== null) return;
    const exited = new Promise<void>((r) => child.once('exit', () => r()));
    child.kill('SIGTERM');
    const kill = setTimeout(() => child.kill('SIGKILL'), 30_000);
    await exited;
    clearTimeout(kill);
  }

  async restart(): Promise<void> {
    await this.down();
    await this.up();
  }

  /** Stops the process and removes its directory. */
  async dispose(): Promise<void> {
    await this.down();
    rmSync(this.dir, { recursive: true, force: true });
  }

  /** The one-time token this start wrote for the first administrator. */
  bootstrapToken(): string {
    return readFileSync(join(this.dir, 'state', 'bootstrap-token'), 'utf8').trim();
  }

  /** Creates the first administrator over the API. */
  async createAdmin(request: APIRequestContext): Promise<void> {
    const res = await request.post(`${this.url}/api/core/v1/auth/setup`, { data: { ...ADMIN, bootstrap_token: this.bootstrapToken() } });
    expect(res.ok(), await res.text()).toBe(true);
  }
}

/** Fills and submits the /login form the page is on. */
export async function signIn(page: Page): Promise<void> {
  await page.getByLabel('Username or email').fill(ADMIN.username);
  await page.getByLabel('Password').fill(ADMIN.password);
  await page.getByRole('button', { name: 'Sign in' }).click();
}

/** The sidebar entry of hello's one page: present exactly while the module is mounted. */
export function moduleNav(page: Page) {
  return page.getByRole('navigation').getByText('Hello', { exact: true });
}

/** Sends a JSON request from the page itself, so it carries the page's cookies and Origin. */
export async function send(page: Page, method: string, path: string, body?: unknown): Promise<{ status: number; body: unknown }> {
  return await page.evaluate(
    async ([m, p, b]) => {
      const res = await fetch(p, { method: m, headers: b === null ? {} : { 'Content-Type': 'application/json' }, body: b });
      const text = await res.text();
      return { status: res.status, body: text === '' ? null : (JSON.parse(text) as unknown) };
    },
    [method, path, body === undefined ? null : JSON.stringify(body)] as const,
  );
}
