// file: web/src/utils/runStatus.test.ts
// version: 1.0.0
// guid: 8d4a1f63-2e95-47c0-b1d8-6f3c9e2a7b54
// last-edited: 2026-12-06

// The SPA's status table against core's run states: every core state maps
// (coreTasks.legacyStatusOf) to a status this table lists, and what the table
// says about it agrees with core's own semantics (@mediacore/shell, which checks
// its lists against core/tasks/client.go).

import { describe, expect, it } from 'vitest';
import { TASK_RUN_STATES, isTerminalRunState } from '@mediacore/shell';
import { legacyStatusOf } from '../services/coreTasks';
import { STATUS_PROPS, classifyStatus, isSettled } from './runStatus';

const live = new Set(['queued', 'waiting_deps', 'running', 'stopping']);

describe.each([...TASK_RUN_STATES])('core state %s', (state) => {
  const status = legacyStatusOf(state);

  it('maps to a listed status', () => {
    expect(Object.keys(STATUS_PROPS)).toContain(status);
  });

  it('is terminal exactly when core says so', () => {
    expect(classifyStatus(status).terminal).toBe(isTerminalRunState(state));
  });

  it('is settled exactly when core will not move it without a restart or a decision', () => {
    expect(isSettled(status)).toBe(!live.has(state));
  });

  it('is retryable only while awaiting a decision', () => {
    expect(classifyStatus(status).retryable).toBe(state === 'awaiting_decision');
  });
});

describe('unknown statuses', () => {
  it('a new interrupted_* is settled, anything else is live', () => {
    expect(isSettled('interrupted_future')).toBe(true);
    expect(isSettled('future_state')).toBe(false);
    expect(legacyStatusOf('future_state')).toBe('future_state');
  });
});
