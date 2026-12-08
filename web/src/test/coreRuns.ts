// file: web/src/test/coreRuns.ts
// version: 1.0.0
// guid: 5e2b9c47-1a63-4f8d-8b07-c4d93e6a2f18
// last-edited: 2026-12-06

// Test helpers for code that reads runs from core's task routes
// (/api/core/v1/tasks) through services/coreTasks. A test written against the
// SPA's legacy statuses names one ('completed', 'interrupted_ask', ...) and
// gets the core run that services/coreTasks maps back to it.

/** The core run state a legacy status comes from (the inverse of coreTasks.legacyStatusOf). */
export const CORE_STATE_OF: Readonly<Record<string, string>> = {
  queued: 'queued',
  waiting_deps: 'waiting_deps',
  running: 'running',
  completed: 'succeeded',
  failed: 'failed',
  canceled: 'canceled',
  interrupted_restart: 'interrupted',
  interrupted: 'interrupted',
  interrupted_quiesced: 'interrupted_quiesced',
  interrupted_dropped: 'interrupted_dropped',
  interrupted_ask: 'awaiting_decision',
};

export interface CoreRunExtra {
  kind?: string;
  mode?: string;
  /** Core's reason token; for a failed run it becomes the row's error_message. */
  reason?: string;
  done?: number;
  total?: number;
  current?: string;
  parent?: string;
  created?: string;
  started?: string;
  finished?: string;
}

/** A core run (tasks.RunPayload) whose SPA status is `status`. */
export function coreRun(id: string, status: string, extra: CoreRunExtra = {}) {
  const state = CORE_STATE_OF[status] ?? status;
  const ended = ['succeeded', 'failed', 'canceled', 'timed_out', 'interrupted_dropped'].includes(state);
  return {
    id,
    kind: extra.kind ?? 'books.library.scan',
    mode: extra.mode ?? 'live',
    state,
    held: false,
    actor: {},
    trigger: 'manual',
    created: extra.created ?? '2026-12-06T10:00:00Z',
    ...(extra.started ? { started: extra.started } : {}),
    ...(extra.finished || ended ? { finished: extra.finished ?? '2026-12-06T10:01:00Z' } : {}),
    done: extra.done ?? 0,
    total: extra.total ?? 0,
    ...(extra.current ? { current: extra.current } : {}),
    ...(extra.parent ? { parent: extra.parent } : {}),
    ...(extra.reason ? { reason: extra.reason } : {}),
  };
}

export function coreJsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

/** GET /runs/{id}'s answer for a run whose SPA status is `status`. */
export function coreRunResponse(id: string, status: string, extra: CoreRunExtra = {}): Response {
  return coreJsonResponse(coreRun(id, status, extra));
}

/** A core Problem answer. */
export function coreProblemResponse(status: number, detail: string, code = 'conflict'): Response {
  return new Response(JSON.stringify({ type: 'about:blank', title: detail, status, code, detail }), {
    status,
    headers: { 'Content-Type': 'application/problem+json' },
  });
}

/** The URL of a fetch call, whether it was given a string, a URL or a Request (the core client sends a Request). */
export function requestUrl(input: unknown): string {
  if (input instanceof Request) return input.url;
  return String(input);
}

/** The method of a fetch call. */
export function requestMethod(input: unknown, init?: RequestInit): string {
  if (input instanceof Request) return input.method;
  return init?.method ?? 'GET';
}

/** The JSON body of a fetch call, or undefined. */
export async function requestJson(input: unknown, init?: RequestInit): Promise<unknown> {
  const raw = input instanceof Request ? await input.clone().text() : (init?.body as string | undefined);
  if (!raw) return undefined;
  try {
    return JSON.parse(raw);
  } catch {
    return raw;
  }
}
