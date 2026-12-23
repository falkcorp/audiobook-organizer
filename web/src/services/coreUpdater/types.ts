// file: web/src/services/coreUpdater/types.ts
// guid: fcbf7dd7-bffd-4943-9e14-be1d472aaf51

// Types of the core updater client: the wire shapes of GET/POST /api/core/v1/updater*
// (05-updater 5U.10) and the errors the client raises. The wire shapes are the
// generated ones (core/openapi/core.json, which carries the updater routes since the
// F8-04b flip mounted them); only the refusal codes and the narrowed unions are kept
// here.
//
// The release asset is never named here. The server picks it (ABO: goreleaser's raw
// binary name, internal/books.CoreOptions()); apply takes a release tag only.

import type { Problem, components } from '@mediacore/api-client';

type Schemas = components['schemas'];

/** core.updater.mode as StatusView serves it (core/updater/types.go Mode.String). */
export type UpdaterMode = 'off' | 'check' | (string & {});

/**
 * Release channel (05-updater 5U.3). The status reports the channel the
 * updater reads: a stored legacy `prerelease` or `develop` is `bleeding-edge`.
 */
export type UpdaterChannel = 'bleeding-edge' | 'nightly' | 'stable' | (string & {});

/** Why the updater cannot act (05-updater 5U.3 Status.DisabledReason). */
export type UpdaterDisabledReason = 'off' | 'dev_build' | 'binary_not_writable' | (string & {});

/** GET /api/core/v1/updater: core/updater.StatusView. Omitted members are absent. */
export type UpdaterStatus = Schemas['core.StatusView'] & {
  mode: UpdaterMode;
  channel: UpdaterChannel;
  disabled_reason?: UpdaterDisabledReason;
};

/** The 202 of check, apply and rollback: the task that now runs. */
export type UpdaterTaskStarted = Schemas['core.updaterStartResponse'];

/** The apply body: a release tag such as v1.2.3. Absent means the release the last check offered. */
export type UpdaterApplyRequest = Schemas['core.updaterApplyRequest'];

/**
 * The 409 codes apply answers before a task exists (updaterhttp mapPrepare; rollback answers
 * binary_not_writable the same way). A malformed
 * tag is a 422 whose top-level code is `validation_failed`; `invalid_version` appears only
 * as a field error's code (see INVALID_VERSION_FIELD_CODE).
 */
export const APPLY_REFUSAL_CODES = [
  'updater_off',
  'unversioned_build',
  'local_build_needs_version',
  'no_update',
  'not_newer',
  'binary_not_writable',
] as const;
/** The field-error code of a malformed apply tag, inside a 422 validation_failed's errors[]. */
export const INVALID_VERSION_FIELD_CODE = 'invalid_version';
export type ApplyRefusalCode = (typeof APPLY_REFUSAL_CODES)[number];

/** One entry of a problem's `errors` array: {field, code, message} (core.Problem). */
export type UpdaterFieldError = NonNullable<Problem['errors']>[number];

/**
 * A non-2xx answer, decoded. `code` is the machine code (`authentication_required`,
 * `interactive_required`, `updater_off`, ...); `legacy_error` when the answer was not
 * problem+json. Carries no request body, header or cookie.
 */
export class UpdaterRequestError extends Error {
  readonly status: number;
  readonly code: string;
  readonly detail: string;
  readonly requestId: string;
  /** Retry-After in ms, when the server sent one (a 503 does), else null. */
  readonly retryAfterMs: number | null;
  readonly requiredPermission: string | undefined;
  readonly fields: readonly UpdaterFieldError[];

  constructor(init: {
    operation: string;
    status: number;
    code: string;
    detail: string;
    requestId: string;
    retryAfterMs: number | null;
    requiredPermission?: string;
    fields?: readonly UpdaterFieldError[];
  }) {
    super(`updater ${init.operation} refused: ${init.status} ${init.code}${init.detail ? ` (${init.detail})` : ''}`);
    this.name = 'UpdaterRequestError';
    this.status = init.status;
    this.code = init.code;
    this.detail = init.detail;
    this.requestId = init.requestId;
    this.retryAfterMs = init.retryAfterMs;
    this.requiredPermission = init.requiredPermission;
    this.fields = init.fields ?? [];
  }

  /** The session is not interactive enough for apply and rollback (core:admin needs one). */
  get needsInteractiveSession(): boolean {
    return this.status === 403 && this.code === 'interactive_required';
  }

  /** An apply the server refused before starting a task (the 409s and the 422). */
  get isApplyRefusal(): boolean {
    if (this.status === 422) return this.fields.some((f) => f.code === INVALID_VERSION_FIELD_CODE);
    return this.status === 409 && (APPLY_REFUSAL_CODES as readonly string[]).includes(this.code);
  }
}

/** A 2xx answer that is not the documented shape (wrong content type, missing member). */
export class UpdaterProtocolError extends Error {
  readonly operation: string;
  constructor(operation: string, message: string) {
    super(`updater ${operation}: ${message}`);
    this.name = 'UpdaterProtocolError';
    this.operation = operation;
  }
}
