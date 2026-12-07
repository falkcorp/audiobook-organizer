// file: web/src/services/api.operationPolling.test.ts
// version: 2.0.0
// guid: de964edc-92bd-4672-8951-7f90a4a5a250
// last-edited: 2026-12-06

// Both API pollers against a stubbed fetch, driven by every core run state
// (TASK_RUN_STATES, which @mediacore/shell checks against core/tasks/client.go).
// A state core never leaves, and every interrupted state and awaiting_decision,
// must stop both pollers on the first read; a live one must keep them polling.
// A poller that missed a settled state would not fail, it would spin forever
// while the UI shows the operation still running.

import { beforeEach, describe, expect, it, vi } from 'vitest';

import { TASK_RUN_STATES } from '@mediacore/shell';
import { pollOperation, pollOperationV2 } from './api';
import { legacyStatusOf } from './coreTasks';

function opResponse(state: string): Response {
  return new Response(
    JSON.stringify({
      id: 'op-1',
      kind: 'books.library.scan',
      mode: 'live',
      state,
      held: false,
      actor: {},
      trigger: 'manual',
      created: '2026-12-06T00:00:00Z',
      done: 0,
      total: 0,
    }),
    { status: 200, headers: { 'Content-Type': 'application/json' } }
  );
}

let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  fetchMock = vi.fn();
  global.fetch = fetchMock as unknown as typeof fetch;
});

const live = ['queued', 'waiting_deps', 'running', 'stopping'];
const settled = TASK_RUN_STATES.filter((s) => !live.includes(s));

const pollers = {
  pollOperation: (id: string) => pollOperation(id, undefined, 0),
  pollOperationV2: (id: string) => pollOperationV2(id, undefined, 0),
};

describe.each(Object.entries(pollers))('%s', (_name, poll) => {
  it('every core state is either live or settled', () => {
    expect(settled.length + live.length).toBe(TASK_RUN_STATES.length);
  });

  it.each(settled)('stops on the first read of %s', async (state) => {
    fetchMock.mockImplementation(async () => opResponse(state));
    const op = await poll('op-1');
    expect(op.status).toBe(legacyStatusOf(state));
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it('stops on an interrupted_* policy the table does not list yet', async () => {
    fetchMock.mockImplementation(async () => opResponse('interrupted_future'));
    await poll('op-1');
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it.each(live)('keeps polling on %s', async (status) => {
    let calls = 0;
    fetchMock.mockImplementation(async () => {
      calls += 1;
      return opResponse(calls <= 3 ? status : 'succeeded');
    });
    const op = await poll('op-1');
    expect(op.status).toBe('completed');
    expect(fetchMock).toHaveBeenCalledTimes(4);
  });
});
