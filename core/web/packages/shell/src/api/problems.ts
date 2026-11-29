// file: core/web/packages/shell/src/api/problems.ts
// version: 0.1.0
// guid: bd3bcbac-8047-4c54-a919-0c94e9345979
// last-edited: 2026-11-20

// Turning an openapi-fetch result into a value or a thrown ApiCallError, and an
// error of any kind into the message a view renders. No failure is swallowed:
// every caller shows the message (07 §7.9.1, the four-states rule).

import { isAbortError } from '@mediacore/api-client';
import type { ShellProblem } from './settingsInterim';

/** A non-2xx answer, carrying the decoded Problem (api-client decodes every error body into one). */
export class ApiCallError extends Error {
  readonly problem: ShellProblem;
  readonly status: number;

  constructor(problem: ShellProblem, status: number) {
    super(thrownProblemMessage(problem));
    this.name = 'ApiCallError';
    this.problem = problem;
    this.status = status;
  }
}

const FALLBACK = 'The request failed.';

/**
 * A Problem's headline: its detail, else its title. For a view that renders the
 * field list (`errors[]`) itself, beside the headline, as SchemaForm's
 * ProblemAlert does: the first field's message must not appear twice there.
 */
export function problemMessage(p: Partial<ShellProblem> | undefined): string {
  return p?.detail || p?.title || FALLBACK;
}

/**
 * The text an ApiCallError carries, for a view that shows one line and no field
 * list: the detail, else the first field's message, else the title. core's
 * validation refusals (httpapi.Invalid) carry no detail and title the status
 * text ("Unprocessable Entity"): what the user must read is errors[0].message.
 */
export function thrownProblemMessage(p: Partial<ShellProblem> | undefined): string {
  return p?.detail || p?.errors?.[0]?.message || p?.title || FALLBACK;
}

/** The text to show for any thrown value (an ApiCallError, a network TypeError, a timeout). */
export function errorMessage(err: unknown): string {
  if (err instanceof Error && err.message) return err.message;
  return FALLBACK;
}

type Result<D> = { data?: D; error?: unknown; response: Response };

/** The data of a successful call; throws ApiCallError for any other answer. */
export async function unwrap<D>(call: Promise<Result<D>>): Promise<D> {
  const res = await call;
  if (!res.response.ok || res.error !== undefined) {
    throw new ApiCallError((res.error ?? {}) as ShellProblem, res.response.status);
  }
  return res.data as D;
}

export { isAbortError };
