// file: web/src/utils/runStatus.ts
// version: 1.0.0
// guid: 6f1d2c84-93b7-4a5e-b0c8-2e7d4a9f1b36
// last-edited: 2026-12-06

// The SPA's run-status vocabulary and what each status means, now that every run
// comes from core's task routes (F5-18 step 6). The SPA still speaks the legacy
// status names it always rendered ('completed', 'interrupted_ask', ...): the core
// tasks client (services/coreTasks.ts) maps each core run state to one of them at
// the boundary (legacyStatusOf), so the pages, the bell and every poller keep
// their literals. This table replaced the generated web/src/generated/ops.ts,
// which describes HEAD's retired v2 registry and is deleted with it in R3.
//
// Every status here is one legacyStatusOf can produce, plus the legacy bare
// 'interrupted', which no longer comes off the wire but stays settled so an old
// cached row never spins a poller. runStatus.test.ts checks this table against
// the core state semantics in @mediacore/shell (TERMINAL_RUN_STATES).

/** Every status the core tasks client hands the SPA. */
export type OperationV2Status =
  | 'queued'
  | 'waiting_deps'
  | 'running'
  | 'completed'
  | 'failed'
  | 'canceled'
  | 'interrupted_dropped'
  | 'interrupted_quiesced'
  | 'interrupted_ask'
  | 'interrupted_restart'
  | 'interrupted';

/**
 * What a status means.
 *  - terminal: the run never moves again.
 *  - settled: a poller may stop (terminal, plus every interrupted status: an
 *    interrupted run does not move again until a restart or a decision).
 *  - retryable: the Activity page offers Retry. Only a run awaiting a decision
 *    can be retried on core (Decide resume); see coreTasks.retryRun.
 *  - discardable: a run nothing executes any more, so its record may be deleted.
 *  - awaitingDecision: the run waits for resume, finish or drop.
 */
export interface StatusProps {
  terminal: boolean;
  settled: boolean;
  retryable: boolean;
  discardable: boolean;
  awaitingDecision: boolean;
}

const live: StatusProps = {
  terminal: false,
  settled: false,
  retryable: false,
  discardable: false,
  awaitingDecision: false,
};
const ended: StatusProps = {
  terminal: true,
  settled: true,
  retryable: false,
  discardable: true,
  awaitingDecision: false,
};
const interrupted: StatusProps = {
  terminal: false,
  settled: true,
  retryable: false,
  discardable: true,
  awaitingDecision: false,
};

export const STATUS_PROPS: Record<OperationV2Status, StatusProps> = {
  queued: live,
  waiting_deps: live,
  running: live,
  completed: ended,
  failed: ended,
  canceled: ended,
  interrupted_dropped: { ...ended },
  interrupted_quiesced: interrupted,
  interrupted_ask: { ...interrupted, retryable: true, awaitingDecision: true },
  interrupted_restart: interrupted,
  interrupted,
};

/** The legacy bare "interrupted" plus every "interrupted_*". */
export function isInterrupted(status: string): boolean {
  return status === 'interrupted' || status.startsWith('interrupted_');
}

/**
 * The props of a status. An unknown interrupted_* status is settled (a newer
 * server's resume policy); any other unknown status is live, so a run in a state
 * this build does not know stays on screen and polled rather than hidden.
 */
export function classifyStatus(status: string): StatusProps {
  if (Object.prototype.hasOwnProperty.call(STATUS_PROPS, status)) {
    return STATUS_PROPS[status as OperationV2Status];
  }
  return isInterrupted(status) ? interrupted : live;
}

export function isSettled(status: string): boolean {
  return classifyStatus(status).settled;
}

export function isRetryable(status: string): boolean {
  return classifyStatus(status).retryable;
}

export function isDiscardable(status: string): boolean {
  return classifyStatus(status).discardable;
}

export function isAwaitingDecisionStatus(status: string): boolean {
  return classifyStatus(status).awaitingDecision;
}
