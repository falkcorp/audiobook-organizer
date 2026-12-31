// file: web/src/services/api.ts
// guid: a0b1c2d3-e4f5-6789-abcd-ef0123456789

// API service layer for audiobook-organizer backend
// Provides typed functions for all backend endpoints

import type { FilterOptions } from '../types';
import type { BackupArchive } from './coreBackups';

import { withOptimisticOperation } from '../utils/withOptimisticOperation';
import { apiFetch } from '../utils/apiFetch';
import { followOperation } from '../utils/followOperation';
import { releaseHold as releaseIntegrationHold } from './coreIntegrations';
import {
  buildUpdateBody,
  diffUpdate,
  parseView,
  type ConfigView,
  type ParsedView,
  type SecretStatus,
  type SecretWrites,
} from './configView';
import { isSettled, type OperationV2Status } from '../utils/runStatus';
import { ApiTimeoutError, unwrapData } from '@mediacore/api-client';
import type {
  ApplyResult as RepairApplyResult,
  Row as RepairRow,
  RowMember as RepairRowMember,
  RowResult as RepairRowResult,
  RowsPage as RepairRowsPage,
} from '../types/generated/repairs';

import { ApiError } from './apiError';
import * as coreIdentity from './coreIdentity';
import * as coreTasks from './coreTasks';

export { ApiError };

// Identity calls live in coreIdentity (core's /api/core/v1 routes); they are
// re-exported here so importers of api.* did not change. API keys are NOT among
// them: a key is made and managed through the books route below
// (/api/v1/auth/api-keys), so it carries the books ambient scopes (core:self,
// books:reading, ...) that a key minted on core's native routes never gets.
export const {
  getAuthStatus,
  setupAdmin,
  login,
  logout,
  getMe,
  updateMe,
  changePassword,
  listAuthProviders,
  oidcStartPath,
  listAdminUsers,
  createTempLoginToken,
} = coreIdentity;

const API_BASE = '/api/v1';

// ---------------------------------------------------------------------------
// Review-route request deadlines
// ---------------------------------------------------------------------------
//
// apiFetch leaves `timeoutMs` opt-in on purpose (see its doc comment): several
// endpoints legitimately run for minutes and a blanket default would break
// them. But the /review route had NO deadline on any of its calls, so a server
// that accepted the connection and then stalled left the reviewer on a spinner
// forever with no error and no retry -- the loading state and the hung state
// were indistinguishable.
//
// These are per-endpoint rather than one shared number because the endpoints
// are not remotely comparable in cost. Each is set generously enough that a
// merely slow response still lands.

/** Cheap pending-count endpoint, polled every 30s. Must not outlive its poll. */
const REVIEW_COUNT_TIMEOUT_MS = 15_000;

/** Review queue list. Server-paginated and small. */
const REVIEW_ITEMS_TIMEOUT_MS = 30_000;

/** Dedup candidate list. Server-paginated, but scoring makes it heavier. */
const DEDUP_CANDIDATES_TIMEOUT_MS = 60_000;

/**
 * Cached metadata review set. Deliberately the most generous of the four. The
 * lane asks for one filtered page at a time (`view=page`), served from the
 * server's review snapshot in seconds once it is built. This is a backstop
 * against a hung connection, not a latency budget. It stays at 300s (raised
 * from 120s on 2026-10-02, when the unpaged list had grown to 39,689 rows, a
 * 93 MB body in 118.8s) because the first request after a restart, before the
 * snapshot warm-up finishes, still waits for a full build.
 */
const CACHED_REVIEW_TIMEOUT_MS = 300_000;

/**
 * Deadline of one selection check. The request is as big as the selection and
 * the server answers from the built snapshot; while the first snapshot after a
 * restart is still building it answers 503 + Retry-After at once instead of
 * waiting, so a slow answer is a stuck one. The lane holds the selection on a
 * timeout and asks again, bounded, exactly as it does for a 503.
 */
export const SELECTION_CHECK_TIMEOUT_MS = 15_000;

/**
 * wrapTrigger is the single seam every op-launching API call funnels through.
 * It inserts an optimistic placeholder into the ops store BEFORE the network
 * call, then reconciles it with the server's real op_id (which schedules a
 * loadFromServer refresh). The bell badge updates instantly; no UI handler
 * needs to remember to call loadFromServer or beginOptimistic.
 *
 * Use for every trigger* / start* function that enqueues a backend op.
 */
function wrapTrigger<T extends { id?: string; operation_id?: string }>(
  opName: string,
  fn: () => Promise<T>
): Promise<T> {
  return withOptimisticOperation(opName, fn, (r) => r?.id ?? r?.operation_id ?? null);
}

export interface DeleteBookResponse {
  message: string;
  blocked?: boolean;
  soft_delete?: boolean;
  // Purge of a trashed book: its listening progress was moved to the copy
  // Audiobookshelf lists before it was purged.
  progress_moved?: boolean;
  // Hard delete of a live book: the copy its listening progress moved to.
  progress_moved_to?: string;
  // Problems that did not stop the delete: after a purge of a trashed book, or
  // a block_hash request that was NOT honoured (a live book still holds the
  // hash, or the holders could not be checked) with the reason.
  warnings?: string[];
}

const buildApiError = async (response: Response, fallbackMessage: string) => {
  const data = await response.json().catch(() => ({}));
  const message =
    typeof (data as { error?: string }).error === 'string'
      ? (data as { error: string }).error
      : fallbackMessage;
  const retryAfter = Number(response.headers?.get?.('Retry-After'));
  const retryAfterMs =
    Number.isFinite(retryAfter) && retryAfter > 0 ? Math.round(retryAfter * 1000) : undefined;
  return new ApiError(message, response.status, data, retryAfterMs);
};

/**
 * The `category` of the 409 an organize or its preview answers when the book's
 * only library copy is retired (server `organizer.CollisionLibraryCopyRetired`):
 * merged into another book, or merged into this same book (the copy of a
 * duplicate pair). A copy in the trash cannot be named here: the server's
 * lookup leaves trashed rows out. Organizing would otherwise write a second
 * copy beside a row the library already treats as gone.
 */
export const ORGANIZE_LIBRARY_COPY_RETIRED = 'library_copy_retired';

/**
 * The `category` of the 409 an organize or its preview answers when the book
 * already has a library copy that is not in its organized place (server
 * `organizer.CollisionLibraryCopyExists`). Organizing one book never moves
 * another book's files, so the copy has to be organized on its own page.
 */
export const ORGANIZE_LIBRARY_COPY_EXISTS = 'library_copy_exists';

/**
 * buildOrganizeError is buildApiError for the organize and preview-organize
 * routes: a 409 in the library_copy_retired or library_copy_exists category gets a
 * message that says what it means and what to do first, instead of the server's
 * one-line error.
 * It names the copy (book id from `copy_book_id`, path from `copy_path`) and
 * does not claim where the copy was merged, because it may have been merged
 * into this very book. The body stays on `data` (book_id, copy_book_id,
 * copy_path). Any other status or category keeps the server's message.
 */
const buildOrganizeError = async (response: Response, fallbackMessage: string) => {
  const err = await buildApiError(response, fallbackMessage);
  const data = err.data as
    { category?: unknown; copy_path?: unknown; copy_book_id?: unknown } | undefined;
  const retired = data?.category === ORGANIZE_LIBRARY_COPY_RETIRED;
  const exists = data?.category === ORGANIZE_LIBRARY_COPY_EXISTS;
  if (response.status !== 409 || !data || (!retired && !exists)) {
    return err;
  }
  const copyId =
    typeof data.copy_book_id === 'string' && data.copy_book_id !== '' ? data.copy_book_id : '';
  const copyPath =
    typeof data.copy_path === 'string' && data.copy_path !== '' ? data.copy_path : '';
  const named = [copyId && `book ${copyId}`, copyPath].filter(Boolean).join(', ');
  const where = named ? ` (${named})` : '';
  if (exists) {
    return new ApiError(
      `Organize declined: this book already has a library copy${where}, and nothing was moved. ` +
        'Organize that copy instead, or move it to the trash first if it is the wrong one.',
      err.status,
      err.data,
      err.retryAfterMs
    );
  }
  const message =
    `Organize declined: this book's only library copy${where} is retired (merged into a book, ` +
    'possibly this one), so organizing would make a second copy beside it. ' +
    'Revive or un-merge the copy first, then organize again.';
  return new ApiError(message, err.status, err.data, err.retryAfterMs);
};

// Response types
export interface BookAuthorEntry {
  id: number;
  name: string;
  role: string;
  position: number;
}

export interface BookNarratorEntry {
  id: number;
  name: string;
  role: string;
  position: number;
}

export interface Book {
  id: string;
  title: string;
  author_id?: number;
  author_name?: string;
  series_id?: number;
  series_name?: string;
  // Request-only key for a PUT; a GET returns the position as
  // series_sequence (int) and series_position_raw (as entered).
  series_position?: number;
  series_sequence?: number;
  series_position_raw?: string;
  file_path: string;
  format?: string;
  duration?: number;
  narrator?: string;
  authors?: BookAuthorEntry[];
  narrators?: BookNarratorEntry[];
  language?: string;
  publisher?: string;
  description?: string;
  cover_image?: string;
  cover_url?: string;
  isbn?: string;
  isbn10?: string;
  isbn13?: string;
  asin?: string;
  open_library_id?: string;
  hardcover_id?: string;
  google_books_id?: string;
  work_id?: string;
  edition?: string;
  genre?: string;
  print_year?: number;
  audiobook_release_year?: number;
  original_filename?: string;
  bitrate?: number;
  codec?: string;
  sample_rate?: number;
  channels?: number;
  bit_depth?: number;
  quality?: string;
  is_primary_version?: boolean;
  version_group_id?: string;
  version_notes?: string;
  file_hash?: string;
  file_size?: number;
  original_file_hash?: string;
  organized_file_hash?: string;
  itunes_path?: string;
  library_state?: string;
  quantity?: number;
  marked_for_deletion?: boolean;
  marked_for_deletion_at?: string;
  // Trash listing only (GET /audiobooks/soft-deleted): a user still has
  // listening progress on this trashed book, which the nightly purge keeps
  // it for when no live version exists to carry the progress to.
  has_progress?: boolean;
  // Short per-user description, e.g. "reader: finished; bob: 42%, at 1:02:03".
  progress_summary?: string;
  // The progress could not be read: has_progress is then not an answer.
  progress_unknown?: boolean;
  quarantine_reason?: string;
  quarantined_at?: string;
  organize_error?: string;
  metadata_provenance?: Record<string, TagSourceValues>;
  metadata_provenance_at?: string;
  created_at: string;
  updated_at: string;
  metadata_updated_at?: string;
  metadata_review_status?: string;
  last_written_at?: string;
  file_exists?: boolean;
  // Audible runtime fields (DUR PR #549)
  audible_runtime_min?: number | null;
  duration_delta_sec?: number | null;
  // MATCH-1: metadata-source deduplication
  metadata_source_hash?: string | null;
  metadata_source_hash_duplicate_count?: number | null;
  // Whisper intro transcription (maintenance.transcribe-book-intros op)
  intro_transcription?: string | null;
  transcribed_title?: string | null;
  transcribed_author?: string | null;
  transcribed_narrator?: string | null;
  intro_transcribed_at?: string | null;
  // Book-level fingerprint signature (whole-file chromaprint synthesis)
  book_sig_v1?: string | null;
  book_sig_segments?: number | null;
  book_sig_built_at?: string | null;
  book_sig_v1_mask?: string | null;
  // 0–100 coverage % of real (non-synthesized) audio in the book sig.
  // null / undefined = full coverage (all files contributed real fingerprints).
  book_sig_coverage_pct?: number | null;
}

export interface Author {
  id: number;
  name: string;
  created_at: string;
}

export interface Series {
  id: number;
  name: string;
  author_id?: number;
  created_at: string;
}

export interface AuthorWithCount {
  id: number;
  name: string;
  book_count: number;
  file_count: number;
  aliases: AuthorAlias[];
}

export interface SeriesWithCount {
  id: number;
  name: string;
  author_id?: number;
  created_at: string;
  book_count: number;
  file_count: number;
  author_name?: string;
}

/**
 * One page of a server-paged entity list (GET /authors, GET /series).
 * `count` is how many rows MATCH the request's filter and search across every
 * page (what the pager needs); `total` is the whole table.
 */
export interface EntityPage<T> {
  items: T[];
  count: number;
  total: number;
}

/** Query for one page of the Authors or Series table; the server does the rest. */
export interface EntityPageParams {
  /** Rows per page. */
  limit: number;
  /** Rows to skip (page * limit). */
  offset: number;
  /** Case-insensitive substring search; empty means none. */
  search?: string;
  /** Endpoint-specific filter (authors: with_books|zero_books|all, series: with_books|empty|all). */
  filter?: string;
  /** Server sort key (a ColumnDef key the server knows). */
  sort?: string;
  order?: 'asc' | 'desc';
}

function entityPageQuery(p: EntityPageParams): string {
  const qs = new URLSearchParams({ limit: String(p.limit), offset: String(p.offset) });
  if (p.search?.trim()) qs.set('q', p.search.trim());
  if (p.filter) qs.set('filter', p.filter);
  if (p.sort) {
    qs.set('sort', p.sort);
    qs.set('order', p.order ?? 'asc');
  }
  return qs.toString();
}

export interface Work {
  id: string;
  title: string;
  author_id?: number;
  series_id?: number;
  author_names?: string;
  alt_titles?: string[];
  description?: string;
  original_publish_year?: number;
  created_at?: string;
  updated_at?: string;
}

export interface TagSourceValues {
  file_value?: string | number | boolean | null;
  fetched_value?: string | number | boolean | null;
  stored_value?: string | number | boolean | null;
  override_value?: string | number | boolean | null;
  override_locked?: boolean;
  /** "repair:<operation id>" when a Repairs apply set the lock; absent for your own lock. */
  lock_source?: string;
  effective_value?: string | number | boolean | null;
  effective_source?: string;
  updated_at?: string;
}

export interface BookTags {
  media_info?: {
    codec?: string;
    bitrate?: number;
    sample_rate?: number;
    channels?: number;
    bit_depth?: number;
    quality?: string;
    duration?: number;
  };
  tags?: Record<string, TagSourceValues>;
}

/** @deprecated Use BookFile instead. Kept for backward compatibility with legacy endpoints. */
export interface BookSegment {
  id: string;
  file_path: string;
  format: string;
  size_bytes: number;
  duration_seconds: number;
  track_number?: number;
  total_tracks?: number;
  active: boolean;
  // Stored BookFile.Missing flag (only changes when a scan or repair notices).
  missing?: boolean;
  // Live os.Stat made for this response: true/false when known, null when the
  // check could not answer (see file_check_error). NOT derived from `missing`.
  file_exists?: boolean | null;
  file_check_error?: string;
}

export interface BookFile {
  id: string;
  book_id: string;
  file_path: string;
  original_filename?: string;
  itunes_path?: string;
  track_number?: number;
  track_count?: number;
  disc_number?: number;
  disc_count?: number;
  title?: string;
  format?: string;
  codec?: string;
  // Seconds.
  duration?: number;
  file_size?: number;
  bitrate_kbps?: number;
  sample_rate_hz?: number;
  channels?: number;
  bit_depth?: number;
  // Hash chain (HASH-CHAIN-2, #1270): download -> original -> post-metadata -> current.
  file_hash?: string;
  download_hash?: string;
  original_file_hash?: string;
  post_metadata_hash?: string;
  // Stored flag; only changes when a scan or repair notices. Compare with
  // file_exists, which is a live disk check made for this response.
  missing: boolean;
  // Set only on a row that belongs to a retired version of this book (a file of
  // a trashed or merged book that was moved onto it). Such a row is returned
  // only by getBookFiles(..., { includeRetired: true }); version_id names the
  // retired version it belongs to. A retired row is not a playable file of the
  // book and cannot be moved, split or deleted.
  retired?: boolean;
  version_id?: string;
  // true/false when the stat answered, null when it could not (permission,
  // I/O error, or the per-request deadline on a hung mount): see file_check_error.
  file_exists?: boolean | null;
  file_check_error?: string;
  // Deluge import fields (DELUGE-1, PR #540)
  deluge_hash?: string | null;
  deluge_original_path?: string | null;
  imported_from_deluge_at?: string | null;
  // Per-file intro transcription: the spoken "<Title> by <Author>, read by
  // <Narrator>" opening, recorded per FILE rather than per book so that a
  // continuation ("...this part includes Chapter 2") is distinguishable from a
  // genuine book start. intro_transcription is the raw Whisper transcript; the
  // transcribed_* fields are what the parser extracted from it and are never
  // treated as canonical metadata.
  intro_transcription?: string | null;
  transcribed_title?: string | null;
  transcribed_author?: string | null;
  transcribed_narrator?: string | null;
  intro_transcribed_at?: string | null;
  transcribe_status?: string | null;
  transcribe_error?: string | null;
  transcribe_attempted_at?: string | null;
  created_at: string;
  updated_at: string;
}

export interface SegmentTags {
  segment_id: string;
  file_path: string;
  format: string;
  size_bytes: number;
  duration_sec: number;
  track_number?: number;
  total_tracks?: number;
  tags: Record<string, string>;
  used_filename_fallback: boolean;
  tags_read_error?: string;
}

export interface ImportPath {
  missing?: boolean;
  id: number;
  path: string;
  name: string;
  enabled: boolean;
  created_at: string;
  last_scan?: string;
  book_count: number;
}

export interface Operation {
  id: string;
  type: string;
  status: string;
  progress: number;
  total: number;
  message: string;
  folder_path?: string;
  created_at: string;
  started_at?: string;
  completed_at?: string;
  error_message?: string;
  errors?: string[];
  result_data?: string;
}

export interface SuggestionRole {
  name?: string;
  ids?: number[];
  variants?: string[];
  reason?: string;
}

export interface SuggestionRoles {
  author?: SuggestionRole;
  narrator?: SuggestionRole;
  publisher?: SuggestionRole;
}

export interface AIAuthorSuggestion {
  group_index: number;
  action: 'merge' | 'split' | 'rename' | 'skip' | 'alias' | 'reclassify';
  canonical_name: string;
  reason: string;
  confidence: 'high' | 'medium' | 'low';
  is_narrator?: number[];
  is_publisher?: number[];
  roles?: SuggestionRoles;
}

export interface OperationLog {
  id: number;
  operation_id: string;
  level: string;
  message: string;
  details?: string;
  /**
   * Structured attributes of a v2 log line (OpLogV2Response.attrs). The
   * scanner's per-file failure lines carry file_path / stage / reason here,
   * and its end-of-run summary carries files_failed / files_listed.
   */
  attrs?: Record<string, unknown>;
  created_at: string;
}

/**
 * OperationV2Status is the SPA's run-status vocabulary (utils/runStatus.ts).
 * Every run now comes from core's task routes; services/coreTasks maps core's
 * run state to one of these names at the boundary (legacyStatusOf), so the
 * pages keep the literals they always compared against.
 */
export type { OperationV2Status } from '../utils/runStatus';

/**
 * isOperationTerminal reports whether a poller must stop: isSettled, i.e. the
 * strict terminal statuses plus every interrupted* status. A deploy-quiesced
 * scan is settled (it will not move again in this session) even though core may
 * re-queue it later, so a poller that waited for it would spin until then.
 *
 * Kept as a named function rather than a bare re-export so the callers and the
 * tests that vi.mock this module keep one stable seam.
 */
export function isOperationTerminal(status: string): boolean {
  return isSettled(status);
}

/**
 * One run as the SPA's operation row. Built from core's run view by
 * operationFromRun; the field names are the ones the pages were written
 * against when runs came from HEAD's v2 registry.
 */
export interface OperationV2 {
  id: string;
  /** The HEAD def id the run's kind maps back to (coreTasks.defIdForRun). */
  def_id: string;
  /** The core kind the run carries. */
  kind?: string;
  /** "preview" or "live". */
  mode?: string;
  /** The kind's module segment ("books", "core"). */
  plugin: string;
  /** The def id: operationDisplayName turns it into the curated label. */
  display_name: string;
  status: OperationV2Status;
  priority: number;
  /** 0 = alert (bell + activity), 1 = activity only: core's run notify ("alert" | "activity"). */
  notify_level: number;
  progress_current: number | null;
  progress_total: number | null;
  progress_message: string | null;
  current_phase: string | null;
  current_item: string | null;
  actor_user_id: string | null;
  parent_id: string | null;
  queued_at: string;
  started_at: string | null;
  completed_at: string | null;
  /**
   * Why a failed or timed-out run ended: core's stored error text when the caller
   * may read it (core:users.view), else core's reason token.
   */
  error_message: string | null;
  resume_count: number;
  trace_id: string | null;
  span_id: string | null;
  /** True while the run awaits a decision: "Finish without resuming" is offered. */
  can_finish?: boolean;
  /** True while a cancelled run is stopping: `status` says running (legacyStatusOf). */
  stopping?: boolean;
}

/**
 * The name a run shows where it carries more than its kind's fixed label. A
 * metadata apply names how many books it covers ("Applying metadata to 70
 * books"), so a run that taps folded into grows its count in place. Every
 * other run returns its def id, which operationDisplayName treats as "no name
 * supplied" and looks up in the label table.
 */
export function runDisplayName(
  defId: string,
  run: { state: string; total?: number | null }
): string {
  if (defId !== 'metadata.batch-apply-cached') return defId;
  const n = run.total ?? 0;
  if (n <= 0) return 'Applying metadata';
  const books = `${n.toLocaleString()} book${n === 1 ? '' : 's'}`;
  return run.state === 'succeeded'
    ? `Applied metadata to ${books}`
    : `Applying metadata to ${books}`;
}

/** One core run as the SPA's operation row. */
export function operationFromRun(run: coreTasks.TaskRunWire): OperationV2 {
  const defId = coreTasks.defIdForRun(run.kind, run.mode);
  const dot = run.kind.indexOf('.');
  const progress = run.current || null;
  return {
    id: run.id,
    def_id: defId,
    kind: run.kind,
    mode: run.mode,
    plugin: dot > 0 ? run.kind.slice(0, dot) : run.kind,
    display_name: runDisplayName(defId, run),
    status: coreTasks.legacyStatusOf(run.state) as OperationV2Status,
    priority: 0,
    notify_level: run.notify === 'activity' ? 1 : 0,
    progress_current: run.done ?? null,
    progress_total: run.total ?? null,
    progress_message: progress,
    current_phase: null,
    current_item: run.current ? run.current : null,
    actor_user_id: run.actor?.user_id ?? null,
    parent_id: run.parent ? run.parent : null,
    queued_at: run.created,
    started_at: run.started ?? null,
    completed_at: run.finished ?? null,
    error_message:
      run.state === 'failed' || run.state === 'timed_out' ? run.error || run.reason || null : null,
    resume_count: 0,
    trace_id: null,
    span_id: null,
    can_finish: run.state === 'awaiting_decision',
    stopping: run.state === 'stopping',
  };
}

/** One day of operation history, in minutes. See getOperationTimeline. */
export const OPERATION_TIMELINE_WINDOW_MINUTES = 24 * 60;

/**
 * How many runs to ask for: core's timeline caps a page at 1000 and defaults to
 * 100, which is not enough for a full day on a busy library (a 72h window on
 * production matched 574 under HEAD). Asking for the maximum keeps a day's
 * history from being silently trimmed to its newest 100.
 */
export const OPERATION_TIMELINE_LIMIT = 1000;

/**
 * Fetch recent runs (GET /api/core/v1/tasks/timeline): every run finished in the
 * last `sinceMinutes` plus every unfinished one, defaulting to 24 hours.
 *
 * The window used to be 15 minutes, which made the operations list look EMPTY
 * after every restart: nothing had completed in the previous quarter hour.
 *
 * A failed request THROWS (an ApiError for a non-2xx, the fetch's own error for a
 * network failure). A server that is down must not render as "no operations",
 * the same thing an idle server shows (WEB-05). A full page is logged: a silently
 * short list always looks like data loss rather than a cap.
 */
export async function getOperationTimeline(
  sinceMinutes = OPERATION_TIMELINE_WINDOW_MINUTES
): Promise<OperationV2[]> {
  const from = new Date(Date.now() - sinceMinutes * 60_000).toISOString();
  const runs = await coreTasks.getTimeline({ from, limit: OPERATION_TIMELINE_LIMIT });
  if (runs.length >= OPERATION_TIMELINE_LIMIT) {
    console.warn(
      `Operation timeline truncated: showing the first ${OPERATION_TIMELINE_LIMIT} runs of the last ${sinceMinutes}m.`
    );
  }
  return runs.map(operationFromRun);
}

/** One run (GET /api/core/v1/tasks/runs/{id}) as the SPA's operation row. */
export async function getOperationV2(
  id: string,
  // Optional: a poller that can be abandoned (a lane switched away, a
  // component unmounted) passes its signal, and a per-request deadline so one
  // hung read cannot stall the loop forever.
  opts?: { signal?: AbortSignal; timeoutMs?: number }
): Promise<OperationV2> {
  let signal = opts?.signal;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let onOuterAbort: (() => void) | undefined;
  if (opts?.timeoutMs && opts.timeoutMs > 0) {
    const ctl = new AbortController();
    timer = setTimeout(() => ctl.abort(new ApiTimeoutError(id, opts.timeoutMs!)), opts.timeoutMs);
    onOuterAbort = () => ctl.abort(opts.signal?.reason);
    opts.signal?.addEventListener('abort', onOuterAbort);
    signal = ctl.signal;
  }
  try {
    return operationFromRun(await coreTasks.getRun(id, { signal }));
  } catch (err) {
    if (signal?.aborted && signal.reason instanceof ApiTimeoutError) throw signal.reason;
    throw err;
  } finally {
    if (timer) clearTimeout(timer);
    if (onOuterAbort) opts?.signal?.removeEventListener('abort', onOuterAbort);
  }
}
export interface SystemStatus {
  status: string;
  /** Health tokens of what is not working right now, for example 'backup_overdue'. */
  degraded?: string[];
  version?: string;
  library_book_count?: number;
  import_book_count?: number;
  total_book_count?: number;
  total_file_count?: number;
  author_count?: number;
  series_count?: number;
  library_size_bytes?: number;
  import_size_bytes?: number;
  total_size_bytes?: number;
  disk_total_bytes?: number;
  disk_used_bytes?: number;
  disk_free_bytes?: number;
  root_directory?: string;
  library: {
    book_count: number;
    folder_count: number;
    total_size: number;
    path?: string;
  };
  import_paths: {
    book_count: number;
    folder_count: number;
    total_size: number;
  };
  memory: {
    alloc_bytes: number;
    total_alloc_bytes: number;
    sys_bytes: number;
    num_gc: number;
    heap_alloc: number;
    heap_sys: number;
  };
  runtime: {
    go_version: string;
    num_goroutine: number;
    num_cpu: number;
    os: string;
    arch: string;
  };
  operations: {
    recent: Operation[];
  };
  app_uptime_seconds?: number;
  system_uptime_seconds?: number;
}

export interface SystemStorage {
  path: string;
  total_bytes: number;
  used_bytes: number;
  free_bytes: number;
  percent_used: number;
  quota_enabled: boolean;
  quota_percent: number;
  user_quotas_enabled: boolean;
}

export interface MetadataSource {
  id: string;
  name: string;
  enabled: boolean;
  priority: number;
  requires_auth: boolean;
  /** Served with blank values (a key means one is saved); left out when a source has none. */
  credentials?: {
    [key: string]: string;
  };
}

export interface EmbeddingConfig {
  enabled: boolean;
  model: string;
  dimensions: number;
  base_url: string;
  vector_backend: string;
  // Per-attempt budget for one embeddings request. 0 = the 30 s default; the
  // backend clamps anything above 90 s. Exists for a cold local model load.
  request_timeout_seconds: number;
}

// The scanner's AI batch knobs (ai_backend.parse_batch_*). HEAD's backend modes
// (embedding_mode, llm_mode, local_*) were folded into the ai integration
// instances at the F7-09 flip and are no settings any more.
export interface AIBackendConfig {
  parse_batch_size?: number;
  parse_batch_timeout_seconds?: number;
  parse_batch_workers?: number;
}

export interface DedupSignalConfig {
  band_certain_min: number;
  band_high_min: number;
  band_medium_min: number;
  band_review_min: number;
}

export interface DedupConfig {
  book_high_threshold: number;
  book_low_threshold: number;
  author_high_threshold: number;
  author_low_threshold: number;
  auto_merge_enabled: boolean;
  embeddings_enabled: boolean;
  llm_auto_merge_high_confidence: boolean;
  on_import_via_scheduler: boolean;
  review_model: string;
  signals: DedupSignalConfig;
}

export interface MetadataScoringConfig {
  embedding_enabled: boolean;
  embedding_min_score: number;
  embedding_best_match: number;
  llm_enabled: boolean;
  llm_rerank_epsilon: number;
  llm_rerank_top_k: number;

  // --- new scoring knobs (TASK-02). All optional; the backend fail-open
  // defaults apply when a field is absent. Names mirror the Go json tags.
  //
  // Transcription boosts (legacy defaults 2.0 / 1.4 / 1.6 / 1.4):
  transcription_title_exact_boost?: number;
  transcription_title_substr_boost?: number;
  transcription_author_boost?: number;
  transcription_narrator_boost?: number;

  // Base-score adjustments. compilation_penalty, rich_metadata_bonus_cap, and
  // f1_min_score are POINTER knobs on the Go side: 0 is a real operator value,
  // so send an empty input as absent (never 0) and an explicit 0 as 0.
  compilation_penalty?: number;
  rich_metadata_field_bonus?: number;
  rich_metadata_bonus_cap?: number;
  f1_min_score?: number;

  // Series boosts (legacy defaults 1.4 / 2.0 / 0.5):
  series_name_match_boost?: number;
  series_number_exact_boost?: number;
  series_number_wrong_penalty?: number;

  // Duration tier VALUE arrays (multiplier/score columns). Tier edges + count
  // stay fixed in code; a mismatched-length array is ignored by the backend.
  duration_tier_multipliers?: number[];
  duration_tier_scores?: number[];

  // Bulk-fetch concurrency (legacy default 4):
  bulk_fetch_workers?: number;

  // Write-back concurrency (default 4). Distinct from bulk_fetch_workers: that
  // pool is network-bound against metadata providers, this one is disk-bound
  // against the library (bulk write-back and batch save-to-files).
  write_back_workers?: number;
}

export interface MaintenanceConfig {
  enabled: boolean;
  window_start: number;
  window_end: number;
  dedup_refresh: boolean;
  series_prune: boolean;
  author_split: boolean;
  tombstone_cleanup: boolean;
  reconcile: boolean;
  purge_deleted: boolean;
  purge_old_logs: boolean;
  db_optimize: boolean;
  library_scan: boolean;
  library_organize: boolean;
  metadata_refresh: boolean;
  library_size_refresh: boolean;
  acoustid_online_lookup: boolean;
  acoustid_nightly_limit: number;
}

export interface ScheduledTaskConfig {
  enabled: boolean;
  interval: number;
  on_startup: boolean;
}

export interface ScheduledTasksConfig {
  dedup_refresh: ScheduledTaskConfig;
  author_split: ScheduledTaskConfig;
  db_optimize: ScheduledTaskConfig;
  metadata_refresh: ScheduledTaskConfig;
  resolve_production_authors: { enabled: boolean; interval: number };
  series_prune: ScheduledTaskConfig;
  ai_dedup_batch: ScheduledTaskConfig;
  reconcile: ScheduledTaskConfig;
}

export interface AutoUpdateConfig {
  enabled: boolean;
  channel: string;
  check_minutes: number;
}

export interface ToolsConfig {
  managed_dir: string;
}

/** One configured mapping from a server-side root to its remote-client forms. */
export interface PathAlias {
  root: string;
  windows?: string;
  unc?: string;
  smb_url?: string;
}

export interface Config {
  /**
   * The fail-safe ceiling on one bulk apply (applycap). Zero or absent means
   * the server default; the lane reads it once at mount, because the page
   * response does not carry it.
   */
  bulk_apply_max_items?: number;

  // Core paths
  root_dir: string;
  path_aliases?: PathAlias[];
  database_path: string;
  database_type: string;
  playlist_dir: string;
  setup_complete?: boolean;

  /**
   * Read-only, computed per request: the config keys an operator layer (the
   * environment, a flag, the config file) is currently forcing. A key listed
   * here cannot be changed from the UI, so the corresponding control must
   * render disabled rather than accept an edit the server will refuse. Never
   * sent back on save.
   */
  env_locked?: string[];
  /**
   * Read-only, computed per request: the same keys as `env_locked`, mapped to
   * WHAT is locking each one, as the server names it: `env NAME`, `flag --x`
   * or `file <name>`. Pass it to describeLock for the copy that tells the
   * operator where to go; a message blaming an environment variable when the
   * cause is a flag on the `ExecStart` line sends them to edit the wrong half
   * of the unit file. Never sent back on save.
   */
  setting_locks?: Record<string, string>;
  /**
   * Read-only: every secret setting (API keys, tokens, passwords) as the
   * server's secret store reports it, by key name: set or not, from where, and
   * a fingerprint. A secret's value never reaches the browser, and there is no
   * masked placeholder either: show the status, and write a new value or clear
   * it with `updateConfig({ secrets, clear_secrets })`. Never sent back on save.
   */
  secret_status?: Record<string, SecretStatus>;
  /**
   * Read-only: the "{token}" placeholders the server's path builder resolves in
   * folder/file naming patterns (organizer.NamingPatternTokens). The Settings
   * naming-pattern help and unknown-token warning render from it. Never sent
   * back on save.
   */
  naming_pattern_tokens?: string[];

  // Library organization
  organization_strategy: string;
  scan_on_startup: boolean;
  auto_organize: boolean;
  folder_naming_pattern: string;
  file_naming_pattern: string;
  create_backups: boolean;
  supported_extensions: string[];
  exclude_patterns?: string[];

  // Storage quotas
  enable_disk_quota: boolean;
  disk_quota_percent: number;
  enable_user_quotas: boolean;

  // Metadata sources are the metadata integration instances since the F7-09
  // flip (services/coreIntegrations, utils/metadataSources); GET /config no
  // longer serves metadata_sources and PUT refuses it.

  // AI parsing
  enable_ai_parsing: boolean;
  // The OpenAI key and the optional acoustid.org client ID are secrets: see
  // `secret_status` (keys `openai_api_key`, `acoustid_api_key`).

  // Performance
  concurrent_scans: number;

  // Caching
  cache_invalidate_on_book_update: boolean;
  metadata_fetch_cache_ttl_days: number;

  // Lifecycle / retention
  purge_soft_deleted_after_days?: number;
  backup_retention_days?: number;
  purge_soft_deleted_delete_files?: boolean;

  // Logging
  log_level: string;

  // Smart apply pipeline
  auto_rename_on_apply?: boolean;
  auto_write_tags_on_apply?: boolean;
  tag_writes_always?: boolean;
  verify_after_write?: boolean;

  // Sub-structs (CFG-1 nested fields)
  embedding?: EmbeddingConfig;
  ai_backend?: AIBackendConfig;
  dedup?: DedupConfig;
  metadata_scoring?: MetadataScoringConfig;
  maintenance?: MaintenanceConfig;
  scheduled?: ScheduledTasksConfig;
  auto_update?: AutoUpdateConfig;
  tools?: ToolsConfig;

  // Deluge integration
  protected_paths?: string[];
}

export interface AuthStatus {
  has_users: boolean;
  auth_enabled?: boolean;
  requires_auth: boolean;
  bootstrap_ready: boolean;
}

export interface AuthUser {
  id: string;
  username: string;
  email: string;
  roles: string[];
  status: string;
  created_at: string;
  /**
   * The caller's effective permissions (for example `collections.manage`), as the
   * server computed them for this session, so the UI can hide controls the server
   * would refuse. Advisory only: every route still enforces its own permission.
   * Always an array here: `normalizeAuthUser` turns an absent field (an older
   * server, or an endpoint that does not report it) into `[]`, which fails closed.
   */
  permissions: string[];
}

/** Defaults `permissions` to `[]` so a missing field means "none", never "all". */
export function normalizeAuthUser(user: AuthUser): AuthUser {
  return { ...user, permissions: Array.isArray(user?.permissions) ? user.permissions : [] };
}

export interface AuthSession {
  id: string;
  user_id: string;
  expires_at: string;
  ip_address?: string;
  user_agent?: string;
  revoked?: boolean;
  created_at: string;
  current?: boolean;
}

// API functions

// Books
export interface BooksPage {
  items: Book[];
  count: number;
}

/** How often a long-running list search (HTTP 202) is polled. */
export const SEARCH_POLL_INTERVAL_MS = 1000;

/** Give up polling a 202 search after this long. */
export const SEARCH_POLL_TIMEOUT_MS = 10 * 60 * 1000;

/**
 * How many times a list request is re-issued after its polled search reports an error.
 * The server answers a re-issued request with the uncached search when the shared one
 * fails, so one failed shared search does not fail the page.
 */
export const SEARCH_ERROR_REISSUES = 2;

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(new DOMException('Aborted', 'AbortError'));
      return;
    }
    const timer = setTimeout(resolve, ms);
    signal?.addEventListener(
      'abort',
      () => {
        clearTimeout(timer);
        reject(new DOMException('Aborted', 'AbortError'));
      },
      { once: true }
    );
  });
}

/**
 * GETs a list URL, riding out the server's long-search path.
 *
 * A search the server cannot finish within its wait (search.result_cache.wait_seconds,
 * default 20 s) is answered `202 {search_id, status, matches_so_far}`. The search keeps
 * running server-side and lands in the result cache, so this polls
 * `GET /search/:search_id` until it reports done and then re-issues the original request,
 * which is then a cache hit. The caller's promise stays pending throughout, which is what
 * keeps the Library's loading spinner up. `onPending` reports progress while it waits.
 *
 * The server answers 202 only to a request that asks for it with `Prefer: respond-async`
 * (RFC 7240), which this sends; any other client simply waits for its result.
 *
 * `allowStale` also sends `Prefer: allow-stale`, which lets the server answer from a cached
 * list that predates a bulk change while it rebuilds. Only the quick-search pickers pass it
 * (the user picks one freshly read row). The Library list never does: bulk actions run on
 * its rows, and must never act on membership that predates a change.
 *
 * A polled search that reports an error is re-issued (up to SEARCH_ERROR_REISSUES times):
 * the server answers the re-issued request with the uncached search when the shared one
 * fails.
 */
async function fetchListWithSearchPoll(
  url: string,
  signal?: AbortSignal,
  onPending?: (matchesSoFar: number) => void,
  allowStale = false
): Promise<Response> {
  const deadline = Date.now() + SEARCH_POLL_TIMEOUT_MS;
  const prefer = allowStale ? 'respond-async, allow-stale' : 'respond-async';
  let errorReissues = 0;
  for (;;) {
    const response = await apiFetch(url, { signal, headers: { Prefer: prefer } });
    if (response.status !== 202) {
      return response;
    }
    const body = await response.json();
    const pending = body.data ?? body;
    const searchId: string | undefined = pending.search_id;
    if (!searchId) {
      return response;
    }
    onPending?.(pending.matches_so_far ?? 0);
    for (;;) {
      if (Date.now() > deadline) {
        throw new Error('Search is still running; try again shortly');
      }
      await sleep(SEARCH_POLL_INTERVAL_MS, signal);
      const poll = await apiFetch(`${API_BASE}/search/${encodeURIComponent(searchId)}`, { signal });
      if (!poll.ok) {
        // Unknown/expired id (e.g. server restart): re-issue the request.
        break;
      }
      const pb = await poll.json();
      const st = pb.data ?? pb;
      onPending?.(st.matches_so_far ?? 0);
      if (st.status === 'error') {
        if (errorReissues >= SEARCH_ERROR_REISSUES) {
          throw new Error(st.error || 'Search failed');
        }
        // Re-issue: the server falls back to the uncached search.
        errorReissues++;
        break;
      }
      if (st.status === 'done') {
        break;
      }
    }
  }
}

/**
 * The book-list request options shared by `getBooks` and
 * `getScopedTagFacets`. One type, one serializer (`buildBookListParams`), so
 * the tag facets are always computed for exactly the request the list ran.
 */
export interface BookListOptions {
  /**
   * Free-text search. Sent as `search`, alongside every other option here.
   *
   * This exists so searching does not mean losing your filters. The old
   * `searchBooksPage` sent ONLY search/limit/offset, so typing in the box
   * silently dropped library_state, tags, field filters and the sort order.
   */
  search?: string;
  sortBy?: string;
  sortOrder?: string;
  tag?: string;
  tags?: string[];
  libraryState?: string;
  filters?: string;
  showFailed?: boolean;
  hasFileErrors?: boolean;
  fingerprintStatus?: 'complete' | 'partial' | 'none';
  coveragePercentMin?: number;
  coveragePercentMax?: number;
  /**
   * Overrides the primary-only default below. Every existing caller wants
   * `is_primary_version=true` (the whole point of the flag), so this stays
   * optional and only an explicit `false` changes behavior — omitting the
   * param entirely so the server (service_query.go: `ParseQueryBoolPtr`
   * returns nil when absent) applies no primary/non-primary filter at all.
   * Needed so the "other versions of this book" link
   * (BookDetailVersionGroup.tsx, TASK-169) can surface non-primary
   * siblings of a version group; a link that kept the primary-only
   * default would show at most one book, defeating its own purpose.
   */
  isPrimaryVersion?: boolean;
  /**
   * Sent as the server's dedicated `series_id` integer param
   * (handlers/audiobooks/handler.go `ParseQueryIntPtr(c, "series_id")`),
   * which lists exactly the books of that series. Not a field filter.
   *
   * Caveat owned by the server: service_query.go tests `search` before
   * `series_id` in one else-if chain, so a request carrying BOTH answers the
   * search and ignores the series.
   */
  seriesId?: number;
  signal?: AbortSignal;
  /** Called while a long search (HTTP 202) is polled, with the matches found so far. */
  onSearchPending?: (matchesSoFar: number) => void;
}

/**
 * Serializes the list predicate (everything but limit/offset) exactly as
 * GET /audiobooks reads it. Used by getBooks and getScopedTagFacets.
 */
export function buildBookListParams(options?: BookListOptions): URLSearchParams {
  const params = new URLSearchParams();
  if (options?.search) params.set('search', options.search);
  if (options?.sortBy) params.set('sort_by', options.sortBy);
  if (options?.sortOrder) params.set('sort_order', options.sortOrder);
  if (options?.tags && options.tags.length > 0) {
    for (const t of options.tags) {
      params.append('tags[]', t);
    }
  } else if (options?.tag) {
    params.set('tag', options.tag);
  }
  if (options?.libraryState) params.set('library_state', options.libraryState);
  if (options?.filters) params.set('filters', options.filters);
  if (options?.showFailed) params.set('show_quarantined', 'true');
  if (options?.hasFileErrors) params.set('has_file_errors', 'true');
  if (options?.fingerprintStatus) params.set('fingerprint_status', options.fingerprintStatus);
  if (options?.coveragePercentMin !== undefined)
    params.set('coverage_percent_min', String(options.coveragePercentMin));
  if (options?.coveragePercentMax !== undefined)
    params.set('coverage_percent_max', String(options.coveragePercentMax));
  if (options?.isPrimaryVersion !== false) params.set('is_primary_version', 'true');
  if (options?.seriesId !== undefined) params.set('series_id', String(options.seriesId));
  return params;
}

export async function getBooks(
  limit = 100,
  offset = 0,
  options?: BookListOptions
): Promise<BooksPage> {
  const params = new URLSearchParams();
  params.set('limit', String(limit));
  params.set('offset', String(offset));
  buildBookListParams(options).forEach((v, k) => params.append(k, v));

  const response = await fetchListWithSearchPoll(
    `${API_BASE}/audiobooks?${params}`,
    options?.signal,
    options?.onSearchPending
  );
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch books');
  }
  const body = await response.json();
  const data = body.data ?? body;
  return { items: data.items ?? [], count: data.count ?? 0 };
}

/**
 * Fetch specific books by id (GET /audiobooks?ids=...), for patching rows in
 * place after a `books.changed` event. Deliberately sends no
 * is_primary_version or filters: the caller already shows these rows and only
 * wants their current state. The server caps a request at 500 ids.
 */
export async function getBooksByIds(ids: string[], signal?: AbortSignal): Promise<Book[]> {
  if (ids.length === 0) return [];
  const out: Book[] = [];
  for (let i = 0; i < ids.length; i += 500) {
    const chunk = ids.slice(i, i + 500);
    const params = new URLSearchParams();
    params.set('ids', chunk.join(','));
    params.set('limit', String(chunk.length));
    const response = await apiFetch(`${API_BASE}/audiobooks?${params}`, {
      credentials: 'include',
      signal,
    });
    if (!response.ok) {
      throw await buildApiError(response, 'Failed to fetch books');
    }
    const body = await response.json();
    const data = body.data ?? body;
    out.push(...((data.items ?? []) as Book[]));
  }
  return out;
}

export interface BookFacets {
  genres: string[];
  languages: string[];
}

export async function getBookFacets(): Promise<BookFacets> {
  const response = await apiFetch(`${API_BASE}/audiobooks/facets`, {
    credentials: 'include',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch facets');
  }
  const body = await response.json();
  const data = body.data ?? body;
  return {
    genres: data.genres ?? [],
    languages: data.languages ?? [],
  };
}

export interface ScopedTagFacets {
  /** Tags carried by at least one matching book; count = matching books carrying it. */
  tags: Array<{ tag: string; count: number }>;
  /** Number of books the request matches. */
  total: number;
}

/**
 * Tag counts over EVERY book the given list request matches (not a page):
 * GET /audiobooks/facets?scoped=1 with the same predicate params as getBooks.
 */
export async function getScopedTagFacets(
  options?: Omit<BookListOptions, 'onSearchPending'>
): Promise<ScopedTagFacets> {
  const params = buildBookListParams(options);
  params.set('scoped', '1');
  const response = await apiFetch(`${API_BASE}/audiobooks/facets?${params}`, {
    credentials: 'include',
    signal: options?.signal,
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch tag facets');
  }
  const body = await response.json();
  const data = body.data ?? body;
  return { tags: data.scoped_tags ?? [], total: data.scoped_total ?? 0 };
}

export async function getBook(id: string): Promise<Book> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${id}`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch book');
  }
  const body = await response.json();
  return body.data;
}

/** The per-book outcome ledger's stages (internal/outcomes). */
export type OutcomeStage =
  | 'metadata_search'
  | 'candidate_apply'
  | 'tag_write'
  | 'cover_embed'
  | 'verify_after_write'
  | 'rename';

export interface BookOutcomeRow {
  stage: OutcomeStage;
  result: 'ok' | 'failed';
  reason?: string;
  at: string;
  op_id?: string;
  detail?: string;
  file_id?: string;
}

/** Older entries folded into one compressed record per book and stage. */
export interface BookOutcomeArchive {
  count: number;
  first: string;
  last: string;
  by_reason: Record<string, number>;
}

export interface BookOutcomes {
  latest: Partial<Record<OutcomeStage, BookOutcomeRow>>;
  recent_failures: BookOutcomeRow[];
  archive: Partial<Record<OutcomeStage, BookOutcomeArchive>>;
}

export interface BookOutcomesArchived {
  stage: OutcomeStage;
  archived: BookOutcomeRow[];
  archived_total: number;
  /** True when archived_total exceeds the rows returned. */
  truncated: boolean;
}

/** GET /audiobooks/:id/outcomes: the book's latest outcome per stage, recent failures and archive summaries. */
export async function getBookOutcomes(id: string, stage?: OutcomeStage): Promise<BookOutcomes> {
  const q = stage ? `?stage=${encodeURIComponent(stage)}` : '';
  const response = await apiFetch(`${API_BASE}/audiobooks/${encodeURIComponent(id)}/outcomes${q}`);
  if (!response.ok) throw await buildApiError(response, 'Failed to load the book history');
  const body = await response.json();
  return body.data ?? body;
}

/** The folded older entries of one stage ("show older"). */
export async function getBookOutcomesArchived(
  id: string,
  stage: OutcomeStage
): Promise<BookOutcomesArchived> {
  const response = await apiFetch(
    `${API_BASE}/audiobooks/${encodeURIComponent(id)}/outcomes?archived=${encodeURIComponent(stage)}`
  );
  if (!response.ok) throw await buildApiError(response, 'Failed to load older history');
  const body = await response.json();
  return body.data ?? body;
}

/** Page size the quick search walks its results with. */
export const SEARCH_PAGE_SIZE = 50;

/** How many times the quick search restarts a walk whose result changed under it. */
export const SEARCH_WALK_RESTARTS = 2;

/**
 * Quick search: every primary-version match for `query`, in relevance order, fetched
 * SEARCH_PAGE_SIZE at a time. It used to stop at one page of 50. `maxResults` caps it for
 * pickers that only show a few; the default is every match. Each page after the first is a
 * slice of the server's cached result, so walking a long list costs one search.
 *
 * The server's list can change between two page fetches (a scan or an edit patches it), which
 * would shift every later page by the number of books inserted or removed ahead of it: a
 * repeated book, or a skipped one. So the walk never keeps a book twice, and when the match
 * count changes mid-walk it starts over (at most SEARCH_WALK_RESTARTS times; after that it
 * returns the de-duplicated walk it has).
 */
export async function searchBooks(
  query: string,
  maxResults = Number.POSITIVE_INFINITY,
  showFailed = false
): Promise<Book[]> {
  let restarts = 0;
  for (;;) {
    const out: Book[] = [];
    const seen = new Set<string>();
    let offset = 0;
    let firstCount: number | undefined;
    let changed = false;
    for (;;) {
      const pageSize = Math.min(SEARCH_PAGE_SIZE, maxResults - out.length);
      if (pageSize <= 0) break;
      let url = `${API_BASE}/audiobooks?search=${encodeURIComponent(query)}&limit=${pageSize}&offset=${offset}&is_primary_version=true`;
      if (showFailed) url += '&show_quarantined=true';
      // A picker: the user chooses one freshly read row, so a list that
      // predates a bulk change while the server rebuilds it is harmless here.
      const response = await fetchListWithSearchPoll(url, undefined, undefined, true);
      if (!response.ok) {
        throw await buildApiError(response, 'Failed to search books');
      }
      const body = await response.json();
      const data = body.data ?? body;
      const items: Book[] = data.items || [];
      const count: number = typeof data.count === 'number' ? data.count : 0;
      if (firstCount === undefined) {
        firstCount = count;
      } else if (count !== firstCount) {
        changed = true;
      }
      for (const item of items) {
        if (!seen.has(item.id)) {
          seen.add(item.id);
          out.push(item);
        }
      }
      offset += pageSize;
      if (changed || items.length === 0 || offset >= count) break;
    }
    if (!changed || restarts >= SEARCH_WALK_RESTARTS) {
      return out.slice(0, Number.isFinite(maxResults) ? maxResults : out.length);
    }
    restarts++;
  }
}

/**
 * @deprecated Use `getBooks(limit, offset, { search, ...filters })` instead.
 *
 * This sends ONLY search/limit/offset/is_primary_version/show_quarantined, so
 * every active filter and the sort order are silently discarded. That was the
 * cause of "search an author while filtered to Organized and get results from
 * every state, with the Filters chip still showing its count". `getBooks` hits
 * the same endpoint and sends the full parameter set.
 *
 * Kept only because removing an exported symbol is a wider change than this
 * fix warrants; it has no production callers.
 */
export async function searchBooksPage(
  query: string,
  limit = 50,
  offset = 0,
  showFailed = false,
  signal?: AbortSignal
): Promise<BooksPage> {
  const params = new URLSearchParams({
    search: query,
    limit: String(limit),
    offset: String(offset),
    is_primary_version: 'true',
  });
  if (showFailed) params.set('show_quarantined', 'true');
  const response = await fetchListWithSearchPoll(`${API_BASE}/audiobooks?${params}`, signal);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to search books');
  }
  const body = await response.json();
  const data = body.data ?? body;
  return { items: data.items ?? [], count: data.count ?? 0 };
}

export async function countBooks(): Promise<number> {
  const response = await apiFetch(`${API_BASE}/audiobooks/count`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to count books');
  }
  const body = await response.json();
  return body.data?.count || 0;
}

export async function countBooksFiltered(options: { libraryState?: string }): Promise<number> {
  const params = new URLSearchParams({ limit: '1', offset: '0' });
  if (options.libraryState) params.set('library_state', options.libraryState);
  const response = await apiFetch(`${API_BASE}/audiobooks?${params}`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to count filtered books');
  }
  const body = await response.json();
  return body.data?.count || 0;
}

export async function getSoftDeletedBooks(
  limit = 100,
  offset = 0,
  olderThanDays?: number
): Promise<{
  items: Book[];
  count: number;
  purgeBreakdown: PurgeBreakdown | null;
  pendingFileRemovals: number | null;
  waitingFileRecords: number | null;
}> {
  const params = new URLSearchParams({
    limit: String(limit),
    offset: String(offset),
  });
  if (olderThanDays && olderThanDays > 0) {
    params.set('older_than_days', String(olderThanDays));
  }
  const response = await apiFetch(`${API_BASE}/audiobooks/soft-deleted?${params.toString()}`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch soft-deleted books');
  }
  const body = await response.json();
  const data = body.data;
  return {
    items: data.items || [],
    count: data.total ?? data.count ?? (data.items ? data.items.length : 0),
    // null until a purge or preview has run since the server started.
    purgeBreakdown: data.purge_breakdown ?? null,
    // Files an earlier purge pass decided to remove and did not finish. They
    // are the purge dialog's work even when the trash is empty. null = the
    // server could not read the journal (unknown, which is not "none").
    pendingFileRemovals: data.files_pending_from_earlier_pass ?? null,
    // Earlier-pass removals whose folder is missing or empty: a purge cannot
    // decide them and does not remove them, so they are NOT in the count above.
    // Only the owner can settle them (forgetWaitingFileRecords). null = unknown.
    waitingFileRecords: data.files_waiting_for_folder ?? null,
  };
}

/**
 * The trash's purgeable-versus-blocked split as the last purge pass or preview
 * measured it (GET /audiobooks/soft-deleted `purge_breakdown`). After a real
 * pass the figures are what REMAINED in the trash.
 */
export interface PurgeBreakdown {
  computed_at: string;
  /** true when a preview produced it, false when a real pass did */
  from_preview: boolean;
  total: number;
  /** how many a purge would remove now */
  purgeable: number;
  /** kept: the book still owns book_file rows */
  owns_files: number;
  /** kept: a trashed book an undo journal still needs (combine, operation-ledger soft-delete or auto-merge loser) */
  undo_possible: number;
  /** kept: a user has listening state and there is no live version to carry it to */
  has_listening_state: number;
  failed: number;
}

/**
 * The result of the library.purge-soft-deleted operation (a preview or a real
 * pass), read from GET /operations/:id/result. The counts are exact; the id
 * lists are capped and `truncated` says when they were.
 */
export interface PurgeResult {
  dry_run?: boolean;
  attempted: number;
  /** books removed (always 0 for a preview) */
  purged: number;
  /** preview only: how many a real pass would purge now */
  purgeable?: number;
  files_deleted: number;
  skipped_owns_files?: number;
  /**
   * books kept because they hold retired versions and no live file row of their
   * own (reason holds_retired_versions): disjoint from `skipped_owns_files`
   */
  skipped_holds_retired_versions?: number;
  /** the ids behind `skipped_holds_retired_versions` (capped; the count is exact) */
  skipped_holds_retired_versions_ids?: string[];
  kept_undo_possible?: number;
  kept_has_progress?: number;
  carried_to_sibling?: number;
  carry_failed?: number;
  failed?: number;
  truncated?: boolean;
  /**
   * The operation ended before it decided every book (cancelled, timed out or
   * failed). The counts are still exact for the books decided so far; the
   * server stores the result on the operation even then.
   */
  stopped_early?: boolean;
  /** why it stopped: "cancelled", "timed out", or other short text */
  stop_reason?: string;
  /**
   * The instant this pass was bound to (RFC 3339, an opaque string: send it back
   * unchanged). A preview returns it; the purge started from that preview must
   * carry it, and then takes no book trashed after it.
   */
  trashed_before?: string;
  /** books trashed after `trashed_before`: left alone, so not in any count above */
  trashed_after_preview?: number;
  /** books still inside the retention window (not trashed long enough yet): left alone, counted in `attempted` */
  not_yet_due?: number;
  /**
   * A purge only: books the preview it is bound to showed as kept that have
   * since become purgeable. Left alone; a new preview lists them.
   */
  not_in_preview?: number;
  /**
   * Preview only: the files a purge with delete_files would remove from disk
   * (capped; `files_to_delete_count` is exact). Listed whether or not the
   * preview was asked for delete_files.
   */
  files_to_delete?: string[];
  files_to_delete_count?: number;
  /** preview only: files a purge keeps (outside the library, protected, or also named by another book, even one that stays in the trash) */
  files_kept?: number;
  /**
   * Preview only: files an earlier purge decided to remove and never got to (it
   * crashed or was stopped). A purge with delete_files removes those too, on top
   * of `files_to_delete`; a purge without it never does. Excludes
   * `files_waiting_for_folder`.
   */
  files_pending_from_earlier_pass?: number;
  /**
   * Preview only: earlier-pass removals whose file is not there and whose
   * folder is missing or empty (a drive that did not mount, or a folder that is
   * gone for good). The purge cannot check them and removes nothing for them;
   * they stay until the folder is back or the owner forgets the records
   * (forgetWaitingFileRecords). Not counted in `files_pending_from_earlier_pass`.
   */
  files_waiting_for_folder?: number;
  /**
   * Preview only: whether a purge with delete_files would be allowed to run (the
   * library root check), or why not. Present on every preview.
   */
  library_root?: LibraryRootStatus;
  /**
   * A purge with delete_files: how many of those earlier files it removed. Not
   * counted in `files_deleted`, which is this purge's own books.
   */
  files_replayed?: number;
  errors: string[];
}

/** The library-root check a preview reports (internal/audiobooks LibraryRootStatus). */
export interface LibraryRootStatus {
  ready: boolean;
  /** The check's own sentence when it is not ready. */
  problem?: string;
  /**
   * Stats of the library from earlier checks that have still not answered (a
   * mount that is not responding). While above zero no delete-files purge starts;
   * only those stats returning, or a restart of the server, clears it.
   */
  hung_stats?: number;
}

/** 202 answer of the purge and preview endpoints: the operation to follow. */
export interface PurgeOperationHandle {
  id: string;
  type: string;
  status: string;
  dry_run: boolean;
}

async function startPurgeOperation(
  path: string,
  method: 'DELETE' | 'POST',
  deleteFiles: boolean,
  olderThanDays: number | undefined,
  failure: string,
  trashedBefore?: string
): Promise<PurgeOperationHandle> {
  const params = new URLSearchParams({
    delete_files: String(deleteFiles),
  });
  if (olderThanDays && olderThanDays > 0) {
    params.set('older_than_days', String(olderThanDays));
  }
  if (trashedBefore) {
    params.set('trashed_before', trashedBefore);
  }
  const response = await apiFetch(`${API_BASE}${path}?${params.toString()}`, { method });
  if (!response.ok) {
    throw await buildApiError(response, failure);
  }
  const body = await response.json();
  return body.data;
}

/**
 * Starts the purge of the soft-deleted books. The server queues the
 * library.purge-soft-deleted operation and answers 202 with its id; the purge
 * runs there. Follow it with awaitPurgeResult. (It used to run inside the
 * request and return the counts.)
 *
 * `trashedBefore` is the `trashed_before` the preview returned, sent back
 * unchanged: the purge is bound to the books that preview showed and takes none
 * trashed after it. The server answers 400 without it, so it is required here.
 */
export function purgeSoftDeletedBooks(
  trashedBefore: string,
  deleteFiles = false,
  olderThanDays?: number
): Promise<PurgeOperationHandle> {
  return startPurgeOperation(
    '/audiobooks/purge-soft-deleted',
    'DELETE',
    deleteFiles,
    olderThanDays,
    'Failed to purge soft-deleted books',
    trashedBefore
  );
}

/**
 * Starts a dry run of the purge: it classifies every trashed book exactly as
 * the purge would and changes nothing. Follow it with awaitPurgeResult.
 */
export function previewPurgeSoftDeleted(
  deleteFiles = false,
  olderThanDays?: number
): Promise<PurgeOperationHandle> {
  return startPurgeOperation(
    '/audiobooks/purge-soft-deleted/preview',
    'POST',
    deleteFiles,
    olderThanDays,
    'Failed to preview the purge'
  );
}

/**
 * Waits for a purge or preview operation and returns its result. `onProgress`
 * receives the operation's progress message and counts while it runs.
 *
 * An operation that ended cancelled, failed or timed out still has a stored
 * result (exact counts for the books decided so far), so it is fetched here
 * too and returned with `stopped_early` set (and `stop_reason` filled from the
 * operation's status when the server did not say). When no result can be
 * fetched for such an operation, this rejects with an error that says the
 * outcome is unknown and names the operation. Rejects with an AbortError when
 * `signal` aborts (the caller went away).
 */
export async function awaitPurgeResult(
  operationId: string,
  onProgress?: (p: { done: number; total: number; message: string }) => void,
  opts?: {
    signal?: AbortSignal;
    intervalMs?: number;
    /** Deadline of each poll request; a poll that takes longer counts as a failed poll. */
    requestTimeoutMs?: number;
    /**
     * Opt in to "a failed poll is not a failed purge": instead of rejecting,
     * keep polling with backoff until the operation ends, calling this once
     * when contact is first lost. Without it a poll error rejects (the
     * preview, which has nothing to protect, uses that).
     */
    onTrouble?: (error: unknown) => void;
  }
): Promise<PurgeResult> {
  const pollOnce = (signal?: AbortSignal) =>
    pollOperationV2(
      operationId,
      (o) =>
        onProgress?.({
          done: o.progress_current ?? 0,
          total: o.progress_total ?? 0,
          message: o.progress_message ?? '',
        }),
      opts?.intervalMs ?? 1000,
      { signal, requestTimeoutMs: opts?.requestTimeoutMs }
    );
  const op = opts?.onTrouble
    ? await followOperation(pollOnce, { signal: opts.signal, onTrouble: opts.onTrouble })
    : await pollOnce(opts?.signal);
  let stored: unknown = null;
  let fetchError: unknown = null;
  try {
    stored = (await getOperationResult(operationId)).result_data;
  } catch (e) {
    fetchError = e;
  }
  const hasResult = stored !== null && typeof stored === 'object';
  if (op.status === 'completed') {
    if (!hasResult) {
      throw fetchError instanceof Error
        ? fetchError
        : new Error('The purge finished but stored no result.');
    }
    return stored as PurgeResult;
  }
  if (hasResult) {
    const r = stored as PurgeResult;
    return {
      ...r,
      stopped_early: true,
      stop_reason: r.stop_reason || stopReasonOfStatus(op.status, op.error_message),
    };
  }
  throw new Error(
    `The purge operation ended as ${op.status}${op.error_message ? ` (${op.error_message})` : ''} ` +
      `and no result was stored, so what it did is unknown. Check operation ${operationId} ` +
      'in the Operations page to see how far it got.'
  );
}

function stopReasonOfStatus(status: string, errorMessage?: string | null): string {
  if (status === 'cancelled' || status === 'canceled') return 'cancelled';
  if (status === 'failed') return errorMessage || 'failed';
  return errorMessage || status;
}

export async function quarantineBook(bookId: string, reason?: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/quarantine`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ reason: reason || 'manually quarantined' }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to quarantine audiobook');
  }
}

export async function unquarantineBook(bookId: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/quarantine`, {
    method: 'DELETE',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to unquarantine audiobook');
  }
}

export interface DiscardProgressResult {
  book_id: string;
  title: string;
  progress_summary?: string;
  users_cleared: number;
  bookmarks_cleared: number;
  files_deleted: number;
  warnings?: string[];
}

/**
 * Discard every user's listening progress on one book in the trash and purge
 * it. The server refuses (409) a book that is not in the trash or still owns
 * files, and records the action in the activity log.
 */
export async function discardProgressAndPurge(bookId: string): Promise<DiscardProgressResult> {
  const response = await apiFetch(
    `${API_BASE}/audiobooks/${encodeURIComponent(bookId)}/discard-progress-and-purge`,
    { method: 'POST' }
  );
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to discard progress and purge');
  }
  const body = await response.json();
  return body.data;
}

/** The files whose removal waits for a folder, as the dialog shows them. */
export interface WaitingFileRecordPaths {
  /** At most `limit` of them, in path order. */
  paths: string[];
  /** How many there are in all; more than `paths.length` when the list is capped. */
  total: number;
  limit: number;
}

/** Reads the files a forget would take (read-only). */
export async function getWaitingFileRecordPaths(): Promise<WaitingFileRecordPaths> {
  const response = await apiFetch(`${API_BASE}/audiobooks/purge-soft-deleted/waiting-file-records`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to list the waiting file records');
  }
  const body = await response.json();
  return body.data;
}

export interface ForgetWaitingFileRecordsResult {
  records_forgotten: number;
  paths_forgotten: number;
  /** Every path whose records were forgotten. */
  forgotten_paths?: string[];
  /** Sent paths that were not waiting any more: nothing was forgotten for them. */
  paths_no_longer_waiting?: number;
  /** Sent paths whose record was kept because the disk changed since they were listed. */
  kept?: { path: string; reason: string }[];
  warnings?: string[];
}

/**
 * The owner's explicit choice to forget the records of the file removals the
 * dialog listed (getWaitingFileRecordPaths): only the paths sent are forgotten.
 * It deletes the records only, never a file or a book, and the server records
 * the action, with every forgotten path, in the activity log (503, nothing
 * deleted, when it cannot).
 */
export async function forgetWaitingFileRecords(
  paths: string[]
): Promise<ForgetWaitingFileRecordsResult> {
  const response = await apiFetch(
    `${API_BASE}/audiobooks/purge-soft-deleted/forget-waiting-file-records`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ paths }),
    }
  );
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to forget the waiting file records');
  }
  const body = await response.json();
  return body.data;
}

/**
 * Cancels a purge PREVIEW the signed-in user started. Needs library.delete (the
 * permission to preview), not settings.manage like cancelOperation, and the
 * server refuses anything that is not the caller's own preview (403 someone
 * else's, 404 a real purge or another operation).
 */
export async function cancelPurgePreview(id: string): Promise<void> {
  const response = await apiFetch(
    `${API_BASE}/audiobooks/purge-soft-deleted/preview/${encodeURIComponent(id)}`,
    { method: 'DELETE' }
  );
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to cancel the purge preview');
  }
}

export async function restoreSoftDeletedBook(bookId: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/restore`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to restore audiobook');
  }
}

export interface RescanBookResult {
  book_id: string;
  old_total: number;
  new_total: number;
  file_count: number;
  files: Array<{
    id?: string;
    path: string;
    old_size: number;
    new_size: number;
    missing: boolean;
  }>;
}

// Re-stats the book's files and corrects FileSize. Despite the historical name
// this does NOT re-read anything -- no tags, no hashing. Use forceRescanBook for
// an actual re-read. Points at /reconcile-files; the old /rescan alias answers
// 410 Gone (retired in 01-P81d).
export async function rescanBookFiles(bookId: string): Promise<RescanBookResult> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/reconcile-files`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to reconcile book files');
  }
  const json = await response.json();
  return json.data ?? json;
}

// Flags ONE book for a full re-read by the next scan. Precise: unchanged
// siblings in the same directory are still skipped, unlike a folder scan with
// force_update, which re-reads everything in scope. Rejects with 409
// (OUTSIDE_SCAN_SCOPE) when the book's folder is outside every import path, the
// library root and the iTunes media root: a scan would not walk it, so nothing
// is flagged. Add the folder as an import path and retry, or scan it with
// force_update.
export async function forceRescanBook(
  bookId: string
): Promise<{ book_id: string; needs_rescan: boolean }> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/force-rescan`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to flag book for rescan');
  }
  const json = await response.json();
  return json.data ?? json;
}

export async function deleteBook(
  bookId: string,
  options: { softDelete?: boolean; blockHash?: boolean } = {}
): Promise<DeleteBookResponse> {
  const params = new URLSearchParams();
  if (options.softDelete) params.set('soft_delete', 'true');
  if (options.blockHash) params.set('block_hash', 'true');
  const query = params.toString();
  const url =
    query.length > 0
      ? `${API_BASE}/audiobooks/${bookId}?${query}`
      : `${API_BASE}/audiobooks/${bookId}`;
  const response = await apiFetch(url, {
    method: 'DELETE',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to delete audiobook');
  }
  return unwrapData(await response.json());
}

export type OverridePayload = {
  value?: unknown;
  locked?: boolean;
  fetched_value?: unknown;
  clear?: boolean;
};

/**
 * PUT /audiobooks/:id's response: the saved book, plus `warnings` when the
 * edit committed only in part (its field locks and overrides, change history
 * or author credits were not saved). The request still succeeds -- the edit
 * landed -- so a caller must show the warnings rather than a plain success.
 */
export type UpdateBookResult = Book & { warnings?: string[] };

/** How many books summarizeUpdateWarnings lists before "and N more". */
export const UPDATE_WARNINGS_SHOWN = 3;

/**
 * One line for the partial-save warnings of several books ("title: w1; w2 |
 * title2: w3"), listing the first UPDATE_WARNINGS_SHOWN books that have any
 * and "and N more" after them, or null when none of them has any. count is
 * every book with a warning, listed or not.
 */
export function summarizeUpdateWarnings(
  perBook: Array<{ label: string; warnings: string[] }>
): { count: number; text: string } | null {
  const lines = perBook
    .filter((b) => b.warnings.length > 0)
    .map((b) => `${b.label}: ${b.warnings.join('; ')}`);
  if (lines.length === 0) return null;
  const shown = lines.slice(0, UPDATE_WARNINGS_SHOWN).join(' | ');
  const more = lines.length - UPDATE_WARNINGS_SHOWN;
  return { count: lines.length, text: more > 0 ? `${shown} and ${more} more` : shown };
}

/** Splits an updateBook result into the book and its partial-save warnings. */
export function splitUpdateWarnings(saved: UpdateBookResult): { book: Book; warnings: string[] } {
  const { warnings, ...book } = saved;
  return { book: book as Book, warnings: warnings ?? [] };
}

export async function updateBook(
  bookId: string,
  updates: Partial<Book> & {
    overrides?: Record<string, OverridePayload>;
    unlock_overrides?: string[];
    force_update?: boolean;
  }
): Promise<UpdateBookResult> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(updates),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to update audiobook');
  }
  const body = await response.json();
  return body.data;
}

// RatingPatchBody is the partial-update payload for PATCH /api/v1/audiobooks/:id/rating.
// Omit a field to leave it unchanged. Pass null to clear it.
export interface RatingPatchBody {
  overall?: number | null;
  story?: number | null;
  performance?: number | null;
  notes?: string | null;
}

// BookRating is the signed-in person's own rating of a book.
export interface BookRating {
  overall?: number;
  story?: number;
  performance?: number;
  notes?: string;
  rated_at?: string;
}

// getBookRating returns the caller's own rating, or null when they have none.
export async function getBookRating(bookId: string): Promise<BookRating | null> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/rating`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to load your rating');
  }
  // Not unwrapData: it gives the envelope back when data is null.
  const answer: { data?: BookRating | null } = await response.json();
  return answer.data ?? null;
}

// patchAudiobookRating changes the caller's own rating of one book and returns
// it. Only fields present in body are touched; omitted fields are unchanged.
export async function patchAudiobookRating(
  bookId: string,
  body: RatingPatchBody
): Promise<BookRating | null> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/rating`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to update rating');
  }
  // Not unwrapData: it gives the envelope back when data is null.
  const answer: { data?: BookRating | null } = await response.json();
  return answer.data ?? null;
}

// batchUpdateBooks applies the same metadata updates to every
// book in `ids` via a single API call. Much faster than N
// individual updateBook calls — one round trip and one DB
// write loop instead of N of each.
export interface BatchUpdateResult {
  updated: number;
  failed: number;
  errors?: string[];
}

export async function batchUpdateBooks(
  ids: string[],
  updates: Record<string, unknown>
): Promise<BatchUpdateResult> {
  const response = await apiFetch(`${API_BASE}/audiobooks/batch`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ids, updates }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to batch update audiobooks');
  }
  return unwrapData(await response.json());
}

export async function getBookTags(
  bookId: string,
  compareId?: string,
  snapshotTimestamp?: string
): Promise<BookTags> {
  const params = new URLSearchParams();
  if (compareId) params.set('compare_id', compareId);
  if (snapshotTimestamp) params.set('snapshot_ts', snapshotTimestamp);
  const query = params.toString();
  const response = await apiFetch(
    `${API_BASE}/audiobooks/${bookId}/tags${query ? `?${query}` : ''}`
  );
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch book tags');
  }
  return unwrapData(await response.json());
}

export interface ChangeLogEntry {
  timestamp: string;
  type: 'tag_write' | 'rename' | 'metadata_apply' | 'import' | 'transcode';
  summary: string;
  details?: Record<string, unknown>;
}

export async function getBookChangelog(bookId: string): Promise<{ entries: ChangeLogEntry[] }> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/changelog`);
  if (!response.ok) return { entries: [] };
  const body = await response.json();
  return body.data;
}

/** @deprecated Use getBookFiles instead. This calls the legacy segments endpoint. */
export async function getBookSegments(bookId: string): Promise<BookSegment[]> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/segments`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch book segments');
  }
  const body = await response.json();
  return body.data;
}

export async function getBookFiles(
  bookId: string,
  // skipDiskCheck: the server stats every file by default (file_exists).
  // Set it when only paths are needed across many books at once; file_exists
  // then comes back null with file_check_error "not checked".
  // includeRetired adds the book's retired rows (flagged retired: true) to the
  // listing; without it they are left out, so every caller that wants "this
  // book's files" keeps getting only the live ones.
  options?: {
    limit?: number;
    offset?: number;
    signal?: AbortSignal;
    skipDiskCheck?: boolean;
    includeRetired?: boolean;
  }
): Promise<{ files: BookFile[]; count: number }> {
  const params = new URLSearchParams();
  if (options?.limit !== undefined) params.append('limit', String(options.limit));
  if (options?.offset !== undefined) params.append('offset', String(options.offset));
  if (options?.skipDiskCheck) params.append('disk_check', 'false');
  if (options?.includeRetired) params.append('include_retired', 'true');
  const qs = params.toString();
  const url = `${API_BASE}/audiobooks/${bookId}/files${qs ? '?' + qs : ''}`;
  const response = await apiFetch(url, { signal: options?.signal });
  if (!response.ok) throw new Error(`Failed to fetch book files: ${response.status}`);
  const body = await response.json();
  return body.data;
}

export async function patchBookFile(
  bookId: string,
  fileId: string,
  patch: { skip_scan?: boolean }
): Promise<BookFile> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/files/${fileId}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(patch),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to update file');
  }
  return unwrapData(await response.json());
}

export async function getSegmentTags(bookId: string, segmentId: string): Promise<SegmentTags> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/segments/${segmentId}/tags`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch segment tags');
  }
  const body = await response.json();
  return body.data;
}

// Cover text: what a vision model read off each of a book's cover images
// (maintenance.cover-text-read). Stored per image; never applied to metadata.
export interface CoverTextFields {
  title?: string;
  subtitle?: string;
  authors?: string[];
  narrators?: string[];
  series?: string;
  series_number?: string;
  publisher?: string;
  other_text?: string[];
}

export interface CoverTextImage {
  hash: string;
  source: 'local' | 'embedded' | 'folder';
  status?: 'ok' | 'error';
  text?: CoverTextFields;
  error?: string;
  model?: string;
  prompt_version?: string;
  read_at?: string;
}

export interface CoverTextResponse {
  book_id: string;
  images: CoverTextImage[];
}

export async function getCoverText(bookId: string): Promise<CoverTextResponse> {
  const response = await apiFetch(
    `${API_BASE}/audiobooks/${encodeURIComponent(bookId)}/cover-text`
  );
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch cover text');
  }
  const body = await response.json();
  return body.data;
}

// Authors
export async function getAuthors(): Promise<Author[]> {
  const response = await apiFetch(`${API_BASE}/authors`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch authors');
  }
  const body = await response.json();
  const data = body.data;
  return data.items || data.authors || [];
}

export async function countAuthors(): Promise<number> {
  const response = await apiFetch(`${API_BASE}/authors/count`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to count authors');
  }
  const body = await response.json();
  const data = body.data;
  return data.count ?? 0;
}

export interface AuthorDedupGroup {
  canonical: Author;
  variants: Author[];
  book_count: number;
  suggested_name?: string;
  split_names?: string[];
  is_production_company?: boolean;
}

/** An author record whose name is not one person's (a list, a role, a title). */
export interface AuthorNameToFix {
  author: Author;
  book_count: number;
  reason: 'combined' | 'role' | 'not_a_person';
}

export interface MergeAuthorsResult {
  merged: number;
  errors: string[];
}

export async function getAuthorDuplicates(): Promise<{
  groups: AuthorDedupGroup[];
  needs_refresh?: boolean;
}> {
  const response = await apiFetch(`${API_BASE}/authors/duplicates`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch author duplicates');
  }
  const body = await response.json();
  const data = body.data;
  return { groups: data.groups || [], needs_refresh: data.needs_refresh };
}

export async function refreshAuthorDuplicates(): Promise<Operation> {
  const response = await apiFetch(`${API_BASE}/authors/duplicates/refresh`, { method: 'POST' });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to start author dedup scan');
  }
  const body = await response.json();
  return body.data;
}

export async function mergeAuthors(keepId: number, mergeIds: number[]): Promise<Operation> {
  const response = await apiFetch(`${API_BASE}/authors/merge`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ keep_id: keepId, merge_ids: mergeIds }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to merge authors');
  }
  const body = await response.json();
  return body.data;
}

/** Page size getBooksByAuthor requests: the server's per-request cap (httputil.ParsePaginationParams). */
export const AUTHOR_BOOKS_PAGE_SIZE = 1000;
/** Hard stop so a server that misreports `count` can never spin the loop forever. */
const AUTHOR_BOOKS_MAX_PAGES = 100;

/**
 * Every book credited to the author, fetched page by page.
 *
 * A bare `?author_id=N` listing is paginated server-side like every other
 * query (default 50, capped at 1000 per request), so one unparameterised
 * request returns only the first page. This walks the pages until it has the
 * server-reported `count` rows or an empty page arrives.
 *
 * A page shorter than requested is NOT the end. Treating it as one only worked
 * while AUTHOR_BOOKS_PAGE_SIZE equalled the server's cap; a server capping
 * lower would have truncated every list at its first page. The next offset is
 * the number of rows collected, so a short page cannot skip rows either. If
 * the page cap runs out before `count` is reached this throws rather than
 * returning a partial list, for the same reason a failed page throws (WEB-04).
 */
export async function getBooksByAuthor(authorId: number): Promise<Book[]> {
  const all: Book[] = [];
  let count: number | undefined;
  for (let page = 0; page < AUTHOR_BOOKS_MAX_PAGES; page++) {
    const params = new URLSearchParams({
      author_id: String(authorId),
      limit: String(AUTHOR_BOOKS_PAGE_SIZE),
      offset: String(all.length),
    });
    const response = await apiFetch(`${API_BASE}/audiobooks?${params}`);
    if (!response.ok) {
      // Deliberately throw rather than returning []: a caller that renders this
      // list in a merge-decision UI (AuthorBooksPopover) must be able to tell a
      // failed fetch apart from an author that genuinely has zero books. See
      // WEB-04. A failure on a later page throws too: a partial list would read
      // as "this author has fewer books" in the same UI.
      throw await buildApiError(response, 'Failed to fetch books for author');
    }
    // The server wraps the list in the standard `{ data: ... }` envelope.
    // Reading `items` off the raw body (as this did before 2026-09-12) always
    // yielded undefined against the real server, so the list was always empty.
    const body = await response.json();
    const data = body.data ?? body;
    const items: Book[] = data.items ?? [];
    all.push(...items);
    if (typeof data.count === 'number') count = data.count;
    if (items.length === 0 || (count !== undefined && all.length >= count)) {
      return all;
    }
  }
  throw new Error(
    `getBooksByAuthor(${authorId}): stopped after ${AUTHOR_BOOKS_MAX_PAGES} pages with ` +
      `${all.length} of ${count ?? 'an unreported number of'} books`
  );
}

export interface AuthorAlias {
  id: number;
  author_id: number;
  alias_name: string;
  alias_type: string;
  created_at: string;
}

export async function createAuthorAlias(
  authorId: number,
  aliasName: string,
  aliasType: string = 'alias'
): Promise<AuthorAlias> {
  const response = await apiFetch(`${API_BASE}/authors/${authorId}/aliases`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ alias_name: aliasName, alias_type: aliasType }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to create author alias');
  }
  const body = await response.json();
  return body.data;
}

export async function deleteAuthorAlias(authorId: number, aliasId: number): Promise<void> {
  const response = await apiFetch(`${API_BASE}/authors/${authorId}/aliases/${aliasId}`, {
    method: 'DELETE',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to delete author alias');
  }
}

export async function resolveProductionAuthor(authorId: number): Promise<Operation> {
  const response = await apiFetch(`${API_BASE}/authors/${authorId}/resolve-production`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to resolve production author');
  }
  const body = await response.json();
  return body.data.operation;
}

/**
 * What POST /audiobooks/combine answers (202): the queued book-combine
 * operation. The combine's outcome is the operation's result
 * (BookCombineOpResult, src/utils/combineOutcome.ts), read with
 * getOperationResult once the operation ends.
 */
export interface CombineBooksStarted {
  /** the v2 operation id; follow it with pollOperationV2 */
  id: string;
  type: string;
  status: string;
  detail?: string;
  created_at?: string;
}

export interface CombineOverride {
  title?: string;
  author?: string;
  narrator?: string;
}

// combineBooks queues a combine of several single-file books into ONE multi-file
// book on the survivor (keepId), soft-deleting the absorbed shells (undoable).
// Distinct from linkBookVersion, which links them as alternate versions in a version
// group. It answers 202 with the operation descriptor; the combine runs there
// (it used to run inside the request and answer 200 with the finished result).
// Refusals made before queueing are ordinary errors: 400 (empty or repeated
// ids), 404 (missing book), 409 (a soft-deleted or protected book, with
// the reason in the message).
// override is optional: non-empty fields overwrite the survivor's metadata after
// the combine (useful when all source books have per-chapter titles).
export async function combineBooks(
  keepId: string,
  mergeIds: string[],
  override?: CombineOverride
): Promise<CombineBooksStarted> {
  const response = await apiFetch(`${API_BASE}/audiobooks/combine`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ keep_id: keepId, merge_ids: mergeIds, override: override ?? null }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to combine books');
  }
  const body = await response.json();
  return body.data;
}

// Series
export async function getSeries(): Promise<SeriesWithCount[]> {
  const response = await apiFetch(`${API_BASE}/series`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch series');
  }
  const body = await response.json();
  const data = body.data;
  return data.items || data.series || [];
}

/**
 * Fetches ONE page of series with counts and author names, searched, filtered,
 * sorted and windowed by the server (WEB-02). getSeries above stays the
 * whole-list read for the Library filter dropdown, which needs every name.
 */
export async function getSeriesPage(
  params: EntityPageParams
): Promise<EntityPage<SeriesWithCount>> {
  const response = await apiFetch(`${API_BASE}/series?${entityPageQuery(params)}`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch series');
  }
  const data = (await response.json()).data;
  const items: SeriesWithCount[] = data.items || data.series || [];
  return {
    items,
    count: data.count ?? items.length,
    total: data.total ?? data.count ?? items.length,
  };
}

export async function countSeries(): Promise<number> {
  const response = await apiFetch(`${API_BASE}/series/count`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to count series');
  }
  const body = await response.json();
  const data = body.data;
  return data.count ?? 0;
}

export async function getSeriesBooks(seriesId: number): Promise<Book[]> {
  const response = await apiFetch(`${API_BASE}/series/${seriesId}/books`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch series books');
  }
  const body = await response.json();
  const data = body.data;
  return data.items || data.books || [];
}

/**
 * awaitSeriesRenameOp reads the 202 `{ data: { id, type, status } }` body a
 * series rename endpoint returns, polls that operation to a terminal state
 * with pollOperation, and resolves with the final operation only when it
 * completed. Any other terminal status rejects with the operation's error.
 */
async function awaitSeriesRenameOp(response: Response, failMessage: string): Promise<Operation> {
  const body = await response.json();
  const opId: string | undefined = body?.data?.id;
  if (!opId) {
    throw new Error(`${failMessage}: the server returned no operation id`);
  }
  let final: Operation;
  try {
    final = await pollOperation(opId, undefined, 1000, SERIES_RENAME_WAIT_MS);
  } catch (err) {
    // The op is still queued or running (another rename may hold the
    // series-rename concurrency key). It stays queued server-side; the
    // dialog stops waiting instead of hanging.
    if (err instanceof OperationPollTimeoutError) {
      throw new Error(`rename still queued (op ${opId})`, { cause: err });
    }
    throw err;
  }
  if (final.status !== 'completed') {
    throw new Error(final.error_message || `${failMessage}: operation ${final.status}`);
  }
  return final;
}

/**
 * renameSeries renames a series through PUT /series/:id/name. The server
 * queues an undoable entities.series-rename operation and answers 202 with its
 * id; this resolves once that operation has completed (see
 * awaitSeriesRenameOp), so callers can refresh straight after.
 */
export async function renameSeries(seriesId: number, name: string): Promise<Operation> {
  const response = await apiFetch(`${API_BASE}/series/${seriesId}/name`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to rename series');
  }
  return awaitSeriesRenameOp(response, 'Failed to rename series');
}

/**
 * undoSeriesRename reverts a completed entities.series-rename operation
 * through POST /operations/:id/revert, so the server's journal decides: the
 * series is renamed back only if it still holds the name that operation set,
 * and a series already back on the old name counts as undone. It rejects when
 * the revert restored nothing or left a row un-reverted (for example because
 * the series was renamed again since), instead of blindly renaming back.
 */
export async function undoSeriesRename(operationId: string): Promise<RevertOperationResult> {
  const result = await revertOperation(operationId);
  if (result.partial || (result.restored ?? 0) === 0) {
    throw new Error(
      result.message || `undo of operation ${operationId} did not restore the series`
    );
  }
  return result;
}

export async function splitSeries(
  seriesId: number,
  bookIds: string[]
): Promise<{ new_series_id: number; books_moved: number }> {
  const response = await apiFetch(`${API_BASE}/series/${seriesId}/split`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ book_ids: bookIds }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to split series');
  }
  const body = await response.json();
  return body.data;
}

export async function deleteSeries(seriesId: number): Promise<void> {
  const response = await apiFetch(`${API_BASE}/series/${seriesId}`, {
    method: 'DELETE',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to delete series');
  }
}

/**
 * Fetches ONE page of authors with counts and aliases. Search, filter, sort and
 * paging all happen on the server (WEB-01): the Authors page used to download
 * the whole table (~17k rows with nested aliases) on every mount and after every
 * merge, delete and undo.
 */
export async function getAuthorsPage(
  params: EntityPageParams
): Promise<EntityPage<AuthorWithCount>> {
  const response = await apiFetch(`${API_BASE}/authors?${entityPageQuery(params)}`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch authors');
  }
  const data = (await response.json()).data;
  const items: AuthorWithCount[] = data.items || data.authors || [];
  return {
    items,
    count: data.count ?? items.length,
    total: data.total ?? data.count ?? items.length,
  };
}

export async function getAuthor(authorId: number): Promise<AuthorWithCount> {
  const response = await apiFetch(`${API_BASE}/authors/${authorId}`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch author');
  }
  const body = await response.json();
  return body.data.author as AuthorWithCount;
}

export async function getAuthorBooks(authorId: number): Promise<Book[]> {
  const response = await apiFetch(`${API_BASE}/authors/${authorId}/books`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch author books');
  }
  const body = await response.json();
  const data = body.data;
  return data.items || data.books || [];
}

export async function deleteAuthor(authorId: number): Promise<void> {
  const response = await apiFetch(`${API_BASE}/authors/${authorId}`, {
    method: 'DELETE',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to delete author');
  }
}

export async function bulkDeleteAuthors(
  ids: number[]
): Promise<{ deleted: number; skipped: number; errors: string[]; total: number }> {
  const response = await apiFetch(`${API_BASE}/authors/bulk-delete`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ids }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to bulk delete authors');
  }
  const body = await response.json();
  return body.data;
}

export async function bulkDeleteSeries(
  ids: number[]
): Promise<{ deleted: number; skipped: number; errors: string[]; total: number }> {
  const response = await apiFetch(`${API_BASE}/series/bulk-delete`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ids }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to bulk delete series');
  }
  const body = await response.json();
  return body.data;
}

// Works
export async function getWorks(): Promise<Work[]> {
  const response = await apiFetch(`${API_BASE}/works`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch works');
  }
  const body = await response.json();
  const data = body.data;
  return data.items || data.works || [];
}

// Import Paths
export async function getImportPaths(signal?: AbortSignal): Promise<ImportPath[]> {
  return (await getImportPathStatus(signal)).importPaths;
}

export async function getImportPathStatus(signal?: AbortSignal): Promise<{
  importPaths: ImportPath[];
  skippedDirtyFolders: number;
}> {
  const response = await apiFetch(`${API_BASE}/import-paths`, { signal });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch import paths');
  }
  const body = await response.json();
  const data = body.data;
  return {
    importPaths: data.import_paths || [],
    skippedDirtyFolders: data.skipped_dirty_folders ?? 0,
  };
}

export async function addImportPath(path: string, name: string): Promise<ImportPath> {
  const response = await apiFetch(`${API_BASE}/import-paths`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ path, name }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to add import path');
  }
  const body = await response.json();
  // Server returns { data: { import_path, scan_operation_id?: string } }
  const data = body.data;
  return (data.import_path ? data.import_path : data) as ImportPath;
}

// Detailed add returning scan operation id when auto-scan kicks off
export interface AddImportPathDetailedResponse {
  importPath: ImportPath;
  scan_operation_id?: string;
}

export async function addImportPathDetailed(
  path: string,
  name: string
): Promise<AddImportPathDetailedResponse> {
  const response = await apiFetch(`${API_BASE}/import-paths`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ path, name }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to add import path');
  }
  const body = await response.json();
  const data = body.data;
  if (data.import_path) {
    return {
      importPath: data.import_path,
      scan_operation_id: data.scan_operation_id,
    };
  }
  // Legacy shape fallback
  return { importPath: data };
}

// Operation status polling

export async function removeImportPath(id: number): Promise<void> {
  const response = await apiFetch(`${API_BASE}/import-paths/${id}`, {
    method: 'DELETE',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to remove import path');
  }
}

// SelectionSpec describes which books an operation targets.
// Either book_ids (explicit list) or filter (resolved server-side) must be set.
export interface SelectionSpec {
  book_ids?: string[];
  filter?: {
    search?: string;
    library_state?: string;
    tag?: string;
    tags?: string[];
    field_filters?: Array<{ field: string; value: string; negated: boolean; quoted?: boolean }>;
    author_id?: number;
    series_id?: number;
  };
}

// startBulkMetadataFetch enqueues a v2 bulk metadata fetch operation.
// Pass a SelectionSpec with either book_ids (explicit page-level selection)
// or filter (cross-page selection, resolved server-side with IsPrimaryVersion=true).
// Returns the operation ID for polling via the bell.
export async function startBulkMetadataFetch(
  selection: SelectionSpec,
  options?: { prefer_audible?: boolean; skip_cached?: boolean }
): Promise<{ operation_id: string }> {
  return wrapTrigger('library.bulk-metadata-fetch', async () => {
    const started = await coreTasks.startDef(
      'library.bulk-metadata-fetch',
      { selection, ...options },
      'Failed to start bulk metadata fetch'
    );
    return { operation_id: started.id };
  });
}

/** What a manual import came to: the result its job stores. */
export interface LibraryImportResult {
  found: number;
  imported: number;
  already_in_library: number;
  /** Copies of listed books, which a scan does not list again. */
  books_not_imported_copy?: number;
  /** The new books, at most 500; `imported` counts all. */
  books: { id: string; title: string; path: string }[];
  left_out: { folder: string; kind: HeldKind; files?: string[]; file_count: number }[];
  files_left_out: number;
  failed?: number;
  failed_sample?: { file_path: string; stage: string; reason: string }[] | null;
}

export async function startLibraryImport(path: string): Promise<{ operation_id: string }> {
  return wrapTrigger('library.import', async () => {
    const started = await coreTasks.startDef(
      'library.import',
      { path },
      'Failed to start manual import'
    );
    return { operation_id: started.id };
  });
}

// Operations

/**
 * triggerOp starts the core kind a HEAD def id maps to (coreTasks.startDef) and
 * returns the run's id. params' dry_run/apply become the start's mode. A
 * debounced start made no run yet and answers id ''.
 */
async function triggerOp(
  defId: string,
  params: Record<string, unknown>,
  failureMessage: string
): Promise<{ id: string }> {
  const started = await coreTasks.startDef(defId, params, failureMessage);
  return { id: started.id };
}

export async function startScan(
  folderPath?: string,
  _priority?: number,
  forceUpdate?: boolean,
  includeRootDir?: boolean
): Promise<{ id: string }> {
  // _priority is accepted and ignored, exactly as before: the legacy route put it
  // in the request body, but libraryScanParams has no priority field, so it was
  // dropped server-side too. Kept in the signature so call sites need no edit.
  //
  // includeRootDir reaches the organized library root WITHOUT disabling the
  // incremental skip cache -- force_update does both at once (it also nils the
  // cache server-side), so it re-hashes every file it touches. Pass this
  // instead of forceUpdate when the goal is coverage, not verification.
  return wrapTrigger('library.scan', () =>
    triggerOp(
      'library.scan',
      { folder_path: folderPath, force_update: forceUpdate, include_root_dir: includeRootDir },
      'Failed to start scan'
    )
  );
}

export async function startTranscode(
  bookId: string,
  opts?: { output_format?: string; bitrate?: number; keep_original?: boolean }
): Promise<{ id: string }> {
  return wrapTrigger('library.transcode', () =>
    triggerOp(
      'library.transcode',
      {
        book_id: bookId,
        output_format: opts?.output_format,
        bitrate: opts?.bitrate,
        keep_original: opts?.keep_original,
      },
      'Failed to start transcode'
    )
  );
}

/**
 * getOperationStatus reads a single run from core's task routes (getOperationV2)
 * in the SPA's legacy Operation shape.
 *
 * Was GET /operations/:id/status, which tried v2 first and FELL BACK to the
 * legacy `operations` table. That fallback is the reason this had to move rather
 * than simply be renamed: the legacy table never transitions rows out of
 * `pending`. Read against production on 2026-08-16 it reported 183 of 200 rows
 * pending, some six days old, while the v2 record for the same period showed
 * 179 completed. Anything that fell through to it got a confidently wrong answer.
 *
 * The v2 field names differ, so the mapping the Go handler used to do
 * (operationV2ToLegacy) happens here instead. Callers keep the `Operation` shape
 * they already consume — this is a change of source, not of contract.
 */
export async function getOperationStatus(id: string): Promise<Operation> {
  const op = await getOperationV2(id);
  return {
    id: op.id,
    type: op.def_id,
    status: op.status,
    progress: op.progress_current ?? 0,
    total: op.progress_total ?? 0,
    message: op.progress_message ?? '',
    created_at: op.queued_at,
    started_at: op.started_at,
    completed_at: op.completed_at,
    error_message: op.error_message,
  } as Operation;
}

/** How long the series rename callers wait for their queued op. */
export const SERIES_RENAME_WAIT_MS = 60_000;

/** Thrown by pollOperation when its optional timeoutMs elapses first. */
export class OperationPollTimeoutError extends Error {
  constructor(
    public readonly operationId: string,
    public readonly lastStatus: string
  ) {
    super(`operation ${operationId} still ${lastStatus}`);
    this.name = 'OperationPollTimeoutError';
  }
}

// Poll an operation until it completes or fails. Calls onProgress with each update.
// With timeoutMs, rejects with OperationPollTimeoutError once that long has
// passed without a terminal status; without it, polls for as long as it takes.
export async function pollOperation(
  id: string,
  onProgress?: (op: Operation) => void,
  intervalMs = 1000,
  timeoutMs?: number
): Promise<Operation> {
  const deadline = timeoutMs === undefined ? undefined : Date.now() + timeoutMs;
  while (true) {
    const op = await getOperationStatus(id);
    onProgress?.(op);
    // Was `op.status === 'cancelled'` (two Ls) against a backend that mints
    // 'canceled' (one L), so this loop never terminated on a cancelled
    // operation — and it recognised none of the interrupted_* statuses either.
    if (isSettled(op.status)) {
      return op;
    }
    if (deadline !== undefined && Date.now() >= deadline) {
      throw new OperationPollTimeoutError(id, op.status);
    }
    await new Promise((r) => setTimeout(r, intervalMs));
  }
}

export interface OptimizeDatabaseResult {
  books_processed: number;
  authors_split: number;
  narrators_split: number;
}

export async function optimizeDatabase(): Promise<OptimizeDatabaseResult> {
  const response = await apiFetch(`${API_BASE}/operations/optimize-database`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to optimize database');
  }
  const body = await response.json();
  return body.data;
}

/**
 * getOperationLogs reads a run's log (GET /api/core/v1/tasks/runs/{id}/log?tail=)
 * as the SPA's log rows: the most recent `limit` lines (1..1000; 0 or less asks
 * for the cap), however long the log is. Row ids count from the log's start.
 */
export async function getOperationLogs(id: string, limit = 50): Promise<OperationLog[]> {
  const { lines: tail, total } = await coreTasks.getRunLogTail(id, limit > 0 ? limit : 1000);
  const offset = total - tail.length;
  return tail.map((l, i) => ({
    id: offset + i + 1,
    operation_id: id,
    level: l.level,
    message: l.message,
    attrs: l.fields,
    created_at: l.at,
  }));
}

export async function getOperationLogsTail(id: string, tail: number): Promise<OperationLog[]> {
  return getOperationLogs(id, tail);
}

/** Cancels a run (POST /api/core/v1/tasks/runs/{id}/cancel), and the runs it enqueued that the caller may cancel. */
export async function cancelOperation(id: string): Promise<void> {
  await coreTasks.cancelRun(id);
}
/** The URL of a run's whole log as a text file (GET /api/core/v1/tasks/runs/{id}/log/download). */
export function operationLogDownloadUrl(id: string): string {
  return coreTasks.runLogDownloadUrl(id);
}

/**
 * discardOperation deletes the record of a run nothing is executing any more
 * (DELETE /api/core/v1/tasks/runs/{id}): row, log and checkpoint, so it leaves the
 * Activity page for good. This is what the Discard button calls. The server
 * answers 409 for a run that is still queued or running: cancel it first.
 */
export async function discardOperation(id: string): Promise<void> {
  await coreTasks.discardRun(id);
}

/**
 * RetryResult: the run a Retry continued. Core retries only a run awaiting a
 * decision, by resuming it in place (Decide resume), so `id` is the retried run.
 */
export interface RetryResult {
  id: string;
  def_id?: string;
  status?: string;
  mode?: 'resumed_in_place';
}

/**
 * retryOperation resumes a run that awaits a decision. Core keeps no params on a
 * run view, so a failed or canceled run cannot be started again with the same
 * params from here: that is refused with a 409 before any request, rather than
 * starting the kind with different (default) params.
 */
export async function retryOperation(id: string): Promise<RetryResult> {
  const op = await getOperationV2(id);
  if (op.status !== 'interrupted_ask') {
    throw new ApiError(
      'Only a run waiting for a decision can be retried; start the task again from its page.',
      409
    );
  }
  const run = await coreTasks.decideRun(id, 'resume');
  return {
    id,
    def_id: op.def_id,
    status: run ? coreTasks.legacyStatusOf(run.state) : undefined,
    mode: 'resumed_in_place',
  };
}

/** FinishResult: the run, re-queued to run only its Finish over the rows it already applied. */
export interface FinishResult {
  id: string;
  def_id?: string;
  status?: string;
  mode?: 'finish_only';
}

/**
 * finishOperation is the third decision on a run that awaits one, next to Retry
 * (resume) and Discard: run the kind's follow-up step over the rows it already
 * applied, without resuming the rest (Decide finish). The server answers 409 for
 * a run that is not waiting for a decision.
 */
export async function finishOperation(id: string): Promise<FinishResult> {
  const run = await coreTasks.decideRun(id, 'finish');
  return {
    id,
    def_id: run ? coreTasks.defIdForRun(run.kind, run.mode) : undefined,
    status: run ? coreTasks.legacyStatusOf(run.state) : undefined,
    mode: 'finish_only',
  };
}

/**
 * Body of a successful POST /operations/:id/revert. `partial` is true when
 * some change rows were left un-reverted: `failed` restores, or
 * `not_restorable` record-only rows (author_delete, narrator_delete). An op
 * with no restorable row at all is refused with a 409 instead.
 */
export interface RevertOperationResult {
  message: string;
  partial: boolean;
  operation_id?: string;
  total?: number;
  restored?: number;
  failed?: number;
  not_restorable?: number;
  not_restorable_types?: Record<string, number>;
  /**
   * Combine rows whose undo finished but left something as it is (a credit
   * or lock added since, an author the combine created that no book credits
   * any more). `message` lists what was left; `kept` names it per row.
   */
  combines_undone_in_part?: number;
  /** Per partially restored row, what the revert left as it is. */
  kept?: string[];
}

export async function revertOperation(operationId: string): Promise<RevertOperationResult> {
  const response = await apiFetch(`${API_BASE}/operations/${operationId}/revert`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to revert operation');
  }
  const body = await response.json().catch(() => ({}));
  return (body?.data ?? body) as RevertOperationResult;
}

// System
export async function getSystemStatus(): Promise<SystemStatus> {
  const response = await apiFetch(`${API_BASE}/system/status`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch system status');
  }
  const body = await response.json();
  return body.data;
}

export async function getSystemStorage(): Promise<SystemStorage> {
  const response = await apiFetch(`${API_BASE}/system/storage`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch system storage');
  }
  const body = await response.json();
  return body.data;
}

// Organize operation
export async function startOrganize(
  folderPath?: string,
  priority?: number,
  bookIds?: string[],
  options?: { fetchMetadataFirst?: boolean }
): Promise<{ id: string }> {
  void priority; // ignored server-side; see startScan
  return wrapTrigger('library.organize', () =>
    triggerOp(
      'library.organize',
      {
        folder_path: folderPath,
        book_ids: bookIds,
        fetch_metadata_first: options?.fetchMetadataFirst,
      },
      'Failed to start organize'
    )
  );
}

// Config
//
// The server serves settings as keys (see configView.ts). The Settings page
// edits a nested `Config`, so getConfig folds the keys into one, and
// updateConfig turns the page's edits back into the keys that changed. What
// the last read or write said is kept as the baseline a save is diffed against:
// a PUT names only keys whose value moved, because the server judges every
// key it is sent (a locked or admin-only key is refused even when its value is
// the one it already has).
//
// A baseline can go stale (another session saved), and a stale one would drop
// an edit that happens to equal the old value, so a save re-reads the config
// when the baseline is older than CONFIG_BASELINE_TTL_MS. A burst of edits
// (one request per keystroke) shares one read.
const CONFIG_BASELINE_TTL_MS = 10_000;
let configBaseline: ParsedView | null = null;
let configBaselineAt = 0;
/** The Config the baseline stands for, returned when a save has nothing to send. */
let configCurrent: Config | null = null;

/** The nested config a parsed View stands for, with the read-only annotations. */
function configFromView(view: ConfigView, parsed: ParsedView): Config {
  return {
    ...(parsed.config as unknown as Config),
    env_locked: parsed.envLocked,
    setting_locks: parsed.settingLocks,
    secret_status: parsed.secretStatus,
    ...(view.naming_pattern_tokens ? { naming_pattern_tokens: view.naming_pattern_tokens } : {}),
  };
}

function adoptView(view: ConfigView): Config {
  const parsed = parseView(view);
  configBaseline = parsed;
  configBaselineAt = Date.now();
  configCurrent = configFromView(view, parsed);
  return configCurrent;
}

/**
 * GET /config as the server serves it: one entry per key, with a class, the
 * lock on it, and, for a secret, its status and never its value.
 */
export async function getConfigView(
  options: { timeoutMs?: number; signal?: AbortSignal } = {}
): Promise<ConfigView> {
  const response = await apiFetch(`${API_BASE}/config`, options);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch config');
  }
  const data = await response.json();
  const view: ConfigView = data.data ?? data;
  adoptView(view);
  return view;
}

/**
 * GET /config folded into the nested `Config` the Settings page edits. `options`
 * bounds the read: without a timeoutMs apiFetch sets no deadline, so a caller
 * that must not wait on a hung server (the review lane's mode read) passes one.
 */
export async function getConfig(
  options: { timeoutMs?: number; signal?: AbortSignal } = {}
): Promise<Config> {
  const response = await apiFetch(`${API_BASE}/config`, options);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch config');
  }
  const data = await response.json();
  return adoptView(data.data ?? data);
}

/** A section of the config where a save may name only the keys it changes. */
type ConfigPatch<T> = {
  [K in keyof T]?: NonNullable<T[K]> extends readonly unknown[]
    ? T[K]
    : NonNullable<T[K]> extends object
      ? ConfigPatch<NonNullable<T[K]>>
      : T[K];
};

/** What a page may change: the plain settings (a section by the keys in it that change), and the secrets by name. */
export type ConfigUpdate = ConfigPatch<
  Omit<Config, 'env_locked' | 'setting_locks' | 'secret_status' | 'naming_pattern_tokens'>
> &
  SecretWrites;

/**
 * PUT /config. Only the settings that differ from what the server last said
 * are sent, with each secret write and clear, as one all-or-nothing request.
 * Resolves to the config as the server now has it; a refusal throws an
 * ApiError whose message names the keys.
 */
export async function updateConfig(updates: ConfigUpdate): Promise<Config> {
  const { secrets, clear_secrets, ...plain } = updates;
  if (!configBaseline || Date.now() - configBaselineAt > CONFIG_BASELINE_TTL_MS) {
    await getConfigView();
  }
  const base = configBaseline as ParsedView;
  const changed = diffUpdate(plain as Record<string, unknown>, base.known, base.baseline);
  const body = buildUpdateBody(changed, { secrets, clear_secrets });
  if (Object.keys(body.set).length === 0 && body.unset.length === 0 && configCurrent) {
    // Nothing differs from what the server has: there is no write to make, and
    // no request to spend on one.
    return configCurrent;
  }
  const response = await apiFetch(`${API_BASE}/config`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to update config');
  }
  const data = await response.json();
  return adoptView(data.data ?? data);
}

/** Result of the setup wizard's server-side OpenAI key check. */
export interface ValidateOpenAIKeyResponse {
  valid: boolean;
  error?: string;
}

/**
 * Ask the backend to verify an OpenAI API key.
 *
 * SEC-9: the setup wizard used to call api.openai.com directly from the
 * browser, which put the raw key in the network log. The key now goes to our
 * own origin and the outbound call happens server-side. A rejected key comes
 * back as 200 + `valid:false`; a key we could not check (OpenAI unreachable or
 * erroring) comes back as a thrown error, so the two stay distinguishable.
 */
export async function validateOpenAIKey(apiKey: string): Promise<ValidateOpenAIKeyResponse> {
  const response = await apiFetch(`${API_BASE}/setup/validate-openai-key`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ api_key: apiKey }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to validate OpenAI API key');
  }
  const data = await response.json();
  return data.data ?? data;
}

export interface TempLoginTokenResponse {
  /** The absolute one-time link (`/login/temp#token=...`); shown once. */
  login_url: string;
}

export interface AdminUserSummary {
  id: string;
  username: string;
  email: string;
  status: string;
  roles: string[];
  /** When the account was created (core's User.created_at). */
  created_at?: string;
  /** Set when the account was merged into another; the server refuses to enable it (409 merged_away). */
  merged_into_user_id?: string;
}

// --- Admin account merge (merge one account into another) ---

export interface UserMergeAccount {
  id: string;
  username: string;
  status: string;
  roles: string[];
  email?: string;
  email_source?: string;
  has_password: boolean;
  merged_into_user_id?: string;
}

/** One linked sign-in. The subject is masked by the server. */
export interface UserMergeIdentity {
  id: string;
  provider: string;
  subject: string;
  email?: string;
  linked_at: string;
  owner_email: boolean;
}

export interface UserMergeFamilyCount {
  rows: number;
  conflicts: number;
}

export interface UserFootprint {
  user: UserMergeAccount;
  identities: UserMergeIdentity[];
  counts: Record<string, number>;
  active_sessions: number;
  unreadable: string[];
}

export type UserMergeOwnerHolder =
  'none' | 'survivor' | 'absorbed' | 'both' | 'no_owner_configured' | '';

/**
 * Core's masked summary of the auth half of a merge. Present only when the
 * server runs under core identity (core owns sign-ins and API keys); absent
 * otherwise. It carries ids, provider names and counts, never a credential.
 */
export interface UserMergeCoreSummary {
  /** Roles the surviving account gains. */
  roles_transferred: string[];
  /** True when the surviving account is an admin after the merge. */
  target_holds_admin: boolean;
  /** An outcome code for the e-mail address, not an address. */
  email: string;
  /** Ids of the API keys that move. The server can send null for none. */
  api_key_ids: string[] | null;
  /** Providers of the sign-ins that move, one entry per sign-in. The server can send null for none. */
  identity_providers: string[] | null;
  /** Access allow-list rows that move. */
  allow_list_rows: number;
}

export interface UserMergePlan {
  survivor_id: string;
  absorbed_id: string;
  survivor: UserMergeAccount;
  absorbed: UserMergeAccount;
  counts: Record<string, UserMergeFamilyCount>;
  conflicts: Array<{ family: string; key: string; outcome: string }>;
  conflict_total: number;
  ops: number;
  /** Empty under core identity: core owns sign-ins, so books has none to list. See `core`. */
  survivor_identities: UserMergeIdentity[];
  /** Empty under core identity; see `survivor_identities`. */
  absorbed_identities: UserMergeIdentity[];
  /** Core's summary of the auth half. Present only under core identity; the page reads sign-ins, keys and allow-list rows from it instead of the two identity lists. */
  core?: UserMergeCoreSummary;
  /** Under core identity the holder is never checked: the wire value is the empty string. */
  owner_identity_holder: UserMergeOwnerHolder;
  owner_identity_on_absorbed: boolean;
  /** True when apply needs the acknowledgement: the account being merged away holds the owner's sign-in, or the plan cannot tell. */
  owner_identity_ack_required: boolean;
  roles_gained: string[];
  email_outcome: string;
  warnings: string[];
  refusals: string[];
  /** Names exactly what apply will write; sent back on apply. */
  digest: string;
}

export interface UserMergeJournal {
  id: string;
  status: 'applying' | 'applied' | 'undoing' | 'undone';
  survivor_id: string;
  absorbed_id: string;
  ops: number;
  cursor: number;
  retired: boolean;
  undo_conflicts?: string[];
  conflict_total: number;
  warnings?: string[];
  error?: string;
  /**
   * An applied merge (core identity) whose straggler sweep did not finish: it
   * is resumed to finish the sweep, and cannot be undone until then.
   */
  sweep_pending?: boolean;
  created_at: string;
  updated_at: string;
  applied_at?: string;
  undone_at?: string;
}

const userMergePath = (absorbedId: string, survivorId: string, action: string) =>
  `${API_BASE}/users/${encodeURIComponent(absorbedId)}/merge-into/${encodeURIComponent(survivorId)}/${action}`;

async function userMergeJSON<T>(response: Response, fallback: string): Promise<T> {
  if (!response.ok) {
    throw await buildApiError(response, fallback);
  }
  const body = await response.json();
  return (body.data ?? body) as T;
}

/** The plan an apply was refused with (a 409 carries the current one), if any. */
export function userMergePlanFromError(err: unknown): UserMergePlan | null {
  if (err instanceof ApiError && err.status === 409) {
    const plan = (err.data as { plan?: UserMergePlan } | undefined)?.plan;
    return plan ?? null;
  }
  return null;
}

export async function getUserFootprint(userId: string): Promise<UserFootprint> {
  const response = await apiFetch(`${API_BASE}/users/${encodeURIComponent(userId)}/footprint`, {
    credentials: 'include',
  });
  return userMergeJSON<UserFootprint>(response, 'Failed to load sign-ins and data');
}

/** Read-only: what merging `absorbedId` into `survivorId` would do. */
export async function previewUserMerge(
  absorbedId: string,
  survivorId: string
): Promise<UserMergePlan> {
  const response = await apiFetch(userMergePath(absorbedId, survivorId, 'preview'), {
    method: 'POST',
    credentials: 'include',
  });
  return userMergeJSON<UserMergePlan>(response, 'Failed to preview the merge');
}

/**
 * Starts the merge as a background operation. A 409 means the accounts changed
 * since the preview (or the merge is refused): userMergePlanFromError gives the
 * current plan.
 */
export async function applyUserMerge(
  absorbedId: string,
  survivorId: string,
  body: { digest: string; acknowledge_owner_identity: boolean }
): Promise<{ operation_id: string }> {
  const response = await apiFetch(userMergePath(absorbedId, survivorId, 'apply'), {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  return userMergeJSON<{ operation_id: string }>(response, 'Failed to start the merge');
}

export async function listUserMerges(): Promise<UserMergeJournal[]> {
  const response = await apiFetch(`${API_BASE}/users/merges`, { credentials: 'include' });
  const data = await userMergeJSON<{ merges?: UserMergeJournal[] }>(
    response,
    'Failed to list merges'
  );
  return data.merges ?? [];
}

export async function resumeUserMerge(journalId: string): Promise<{ operation_id: string }> {
  const response = await apiFetch(
    `${API_BASE}/users/merges/${encodeURIComponent(journalId)}/resume`,
    { method: 'POST', credentials: 'include' }
  );
  return userMergeJSON<{ operation_id: string }>(response, 'Failed to resume the merge');
}

export async function undoUserMerge(journalId: string): Promise<{ operation_id: string }> {
  const response = await apiFetch(
    `${API_BASE}/users/merges/${encodeURIComponent(journalId)}/undo`,
    { method: 'POST', credentials: 'include' }
  );
  return userMergeJSON<{ operation_id: string }>(response, 'Failed to undo the merge');
}

// Version Management
export async function getBookVersions(bookId: string): Promise<Book[]> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/versions`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch book versions');
  }
  const body = await response.json();
  return body.data?.versions || [];
}

export async function linkBookVersion(bookId: string, otherBookId: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/versions`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ other_id: otherBookId }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to link book version');
  }
}

export async function unlinkBookVersion(bookId: string, otherBookId: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/versions`, {
    method: 'DELETE',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ other_id: otherBookId }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to unlink book version');
  }
}

export async function setPrimaryVersion(bookId: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/set-primary`, {
    method: 'PUT',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to set primary version');
  }
}

// Split selected segments into a new version (new book in same version group)
export async function splitVersion(bookId: string, segmentIds: string[]): Promise<Book> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/split-version`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ segment_ids: segmentIds }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to split version');
  }
  const body = await response.json();
  return body.data;
}

// Split selected segments into independent new books (one per segment).
// Unlike splitVersion, new books are NOT version-linked to the source.
export async function splitSegmentsToBooks(
  bookId: string,
  segmentIds: string[]
): Promise<{ created_books: Book[]; count: number }> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/split-to-books`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ segment_ids: segmentIds }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to split segments to books');
  }
  const body = await response.json();
  return body.data;
}

// Move segments from one book to another (must be in same version group)
export async function moveSegments(
  bookId: string,
  segmentIds: string[],
  targetBookId: string
): Promise<void> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/move-segments`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ segment_ids: segmentIds, target_book_id: targetBookId }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to move segments');
  }
}

// File Import

/**
 * What POST /import/file actually returns. The server sends id/title/file_path
 * plus, when `organize` was requested, EITHER organize_operation_id (queued) OR
 * organize_skipped (declined, with the reason).
 *
 * This used to be typed as plain `Book`, which was an over-claim on the three
 * fields and — once the server started reporting organize outcomes — silently
 * discarded them. The server writes three distinct refusal reasons; before this
 * type existed, no consumer could read any of them, so a declined organize
 * still showed the caller "Import started successfully."
 */
export interface ImportFileResult extends Partial<Book> {
  id: string;
  title: string;
  file_path: string;
  organize_operation_id?: string;
  organize_skipped?: string;
}

export async function importFile(filePath: string, organize = false): Promise<ImportFileResult> {
  const response = await apiFetch(`${API_BASE}/import/file`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ file_path: filePath, organize }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to import file');
  }
  const body = await response.json();
  return body.data;
}

/** One file of a folder import, in playback order (disc, then track). */
export interface ImportFolderFile {
  file_name: string;
  track_number: number;
  disc_number?: number;
}

/** What POST /import/folder returns: the ONE book the folder became. */
export interface ImportFolderResult {
  id: string;
  title: string;
  folder_path: string;
  file_count: number;
  files: ImportFolderFile[];
  author_resolved: boolean;
  organize_operation_id?: string;
  organize_skipped?: string;
}

/**
 * Imports every audio file directly in `folderPath` as one book. The call is
 * synchronous (it can take a while on a big folder while files are hashed) and
 * never moves a file; `organize` queues library.organize afterwards. Refusals
 * (400/403/404/409 with code CONFLICT or FOLDER_HELD) carry the server's message.
 */
export async function importFolder(
  folderPath: string,
  organize = false
): Promise<ImportFolderResult> {
  const response = await apiFetch(`${API_BASE}/import/folder`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ folder_path: folderPath, organize }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to import folder');
  }
  const body = await response.json();
  return body.data;
}

// Series dedup
export interface SeriesBookSummary {
  id: string;
  title: string;
  cover_url?: string;
}

export interface SeriesWithBooks extends Series {
  books?: SeriesBookSummary[];
  author_name?: string;
}

export interface SeriesDupGroup {
  name: string;
  count: number;
  series: SeriesWithBooks[];
  suggested_name?: string;
  match_type?: string;
}

export async function getSeriesDuplicates(): Promise<{
  groups: SeriesDupGroup[];
  count: number;
  total_series: number;
  needs_refresh?: boolean;
}> {
  const response = await apiFetch(`${API_BASE}/series/duplicates`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch series duplicates');
  }
  const body = await response.json();
  return body.data;
}

export async function refreshSeriesDuplicates(): Promise<Operation> {
  const response = await apiFetch(`${API_BASE}/series/duplicates/refresh`, { method: 'POST' });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to start series dedup scan');
  }
  const body = await response.json();
  return body.data;
}

// Dedup validation
export interface ValidationResult {
  source: string;
  title: string;
  author: string;
  series?: string;
  series_position?: string;
  cover_url?: string;
  isbn?: string;
}

export async function validateDedupEntry(
  query: string,
  type: 'series' | 'author' | 'book' = 'series'
): Promise<{ results: ValidationResult[]; query: string; type: string }> {
  const response = await apiFetch(`${API_BASE}/dedup/validate`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ query, type }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to validate dedup entry');
  }
  const body = await response.json();
  return body.data;
}

export interface SeriesDedupResult {
  merged: number;
  remaining_series: number;
  errors: string[];
}

/**
 * Runs the series-dedup operation.
 *
 * `dryRun` is REQUIRED rather than optional on purpose. The server defaults an
 * absent `dry_run` to true -- a bare POST previews and writes nothing -- which
 * is the right default for an op that deletes series rows. But that makes an
 * omitted argument here silently mean "preview", and the one caller is a
 * confirm dialog whose text promises an irreversible merge. Forcing every
 * caller to say which one it wants keeps the safe server default without
 * letting a caller inherit it by accident.
 */
export async function deduplicateSeries(dryRun: boolean): Promise<Operation> {
  const response = await apiFetch(`${API_BASE}/series/deduplicate`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ dry_run: dryRun }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to deduplicate series');
  }
  const body = await response.json();
  return body.data;
}

export async function mergeSeriesGroup(
  keepId: number,
  mergeIds: number[],
  customName?: string
): Promise<Operation> {
  const body: Record<string, unknown> = { keep_id: keepId, merge_ids: mergeIds };
  if (customName) body.custom_name = customName;
  const response = await apiFetch(`${API_BASE}/series/merge`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to merge series');
  }
  const respBody = await response.json();
  return respBody.data;
}

export interface SeriesPrunePreviewGroup {
  name: string;
  canonical_id: number;
  merge_ids: number[] | null;
  book_count: number;
  type: 'duplicate' | 'orphan';
}

export interface SeriesPrunePreview {
  groups: SeriesPrunePreviewGroup[];
  duplicate_count: number;
  orphan_count: number;
  total_count: number;
}

export async function seriesPrunePreview(): Promise<SeriesPrunePreview> {
  const response = await apiFetch(`${API_BASE}/series/prune/preview`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to get series prune preview');
  }
  const body = await response.json();
  return body.data;
}

export async function seriesPrune(): Promise<Operation> {
  const response = await apiFetch(`${API_BASE}/series/prune`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to prune series');
  }
  const body = await response.json();
  return body.data;
}

/**
 * updateSeriesName renames a series through PATCH /series/:id. Like
 * renameSeries, the server queues an undoable entities.series-rename operation
 * (202 plus its id) and this resolves with the completed operation. It used to
 * resolve with the updated Series; the one caller ignored that value and
 * refetches instead.
 */
export async function updateSeriesName(id: number, name: string): Promise<Operation> {
  const response = await apiFetch(`${API_BASE}/series/${id}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to update series name');
  }
  return awaitSeriesRenameOp(response, 'Failed to update series name');
}

/** MetadataScoreStep mirrors metafetch.ScoreStep. `op` is the same vocabulary as
 *  WaterfallStep in components/review/evidence/types.ts -- keep the three in sync. */
export interface MetadataScoreStep {
  id: string;
  label: string;
  op: 'base' | 'multiply' | 'add' | 'replace';
  /** The base value, the multiplier, the addend, or the replacement, per `op`. */
  operand: number;
  /** Running total AFTER this step. For display; recompute from `operand` to verify. */
  running: number;
  detail?: string;
  /** True when the operand was clamped by a configured cap. */
  capped?: boolean;
  /** A multiply step that lowers `score` because a field is absent (no author,
   *  no narrator) and which `rank_score` leaves out (counts it as x1). */
  rank_neutral?: boolean;
  /** A replace step's value in `rank_score` when it differs from `operand`. */
  rank_operand?: number;
}

/** MetadataScoreBreakdown mirrors metafetch.ScoreBreakdown. */
export interface MetadataScoreBreakdown {
  score: number;
  steps: MetadataScoreStep[];
  /** `score` with every rank_neutral step as x1; absent on a breakdown cached
   *  before it existed. */
  rank_score?: number;
}

/** MetadataCandidate.transcription_runtime_check: why a transcription match was not trusted. */
export interface TranscriptionRuntimeCheck {
  verdict: 'fragment' | 'runtime_mismatch' | 'runtime_unknown';
  detail: string;
  local_sec?: number;
  cand_sec?: number;
}

export interface MetadataCandidate {
  candidate_hash?: string;
  title: string;
  author: string;
  narrator?: string;
  series?: string;
  series_position?: string;
  year?: number;
  publisher?: string;
  isbn?: string;
  isbn10?: string;
  isbn13?: string;
  asin?: string;
  genre?: string;
  subtitle?: string;
  abridged?: boolean;
  explicit?: boolean;
  page_count?: number;
  series_secondary?: string;
  series_secondary_position?: string;
  cover_url?: string;
  description?: string;
  duration_sec?: number;
  duration_delta_sec?: number;
  language?: string;
  source: string;
  score: number;
  /** `score` without the missing-author / missing-narrator penalties: the value
   *  the Search and Browse dialogs order their list by (see rankScoreOf).
   *  Absent on a row cached before it existed. */
  rank_score?: number;
  /** Audible overall star rating (1–5 scale). Absent when not provided. */
  audible_rating_overall?: number;
  /** Number of Audible star ratings. */
  audible_rating_count?: number;
  /** Google Books average rating (1–5 scale). Absent when not provided. */
  google_rating_average?: number;
  /** Number of Google Books ratings. */
  google_rating_count?: number;
  /** True when this candidate's title, author, or narrator matched the book's
   *  Whisper-transcribed intro, causing a score multiplier to be applied.
   *  Use as a filter to find books where audio data confirmed the match. */
  transcription_boosted?: boolean;
  /** Set when the audio intro matched this candidate but its runtime did not
   *  confirm it, so the transcription boost was withheld. The row shows it as a
   *  chip. verdict: 'fragment' (the files are a small part of the candidate's
   *  runtime), 'runtime_mismatch' (off by more than 10%) or 'runtime_unknown'
   *  (a side has no comparable runtime). */
  transcription_runtime_check?: TranscriptionRuntimeCheck;
  /** Read from the local author catalog (harvested Audible listings) rather
   *  than asked of the provider live. Source stays the provider's name. */
  from_catalog?: boolean;
  /** Which stand-in question the batch fetch asked to find this candidate:
   *  'transcribed_title' (the audio intro's title), 'title' (the book's own),
   *  'folder_volume', 'folder_title', 'file_stem' or 'series_volume'. Absent on a row cached
   *  before the ladder. */
  search_query_source?: string;
  /** The text that stand-in searched for. */
  search_query?: string;
  /** True when the book's audio intro names a different work than the book's
   *  own title, so the transcript-first search may have asked about the wrong
   *  book. Such a candidate is review-only, never auto-applied. */
  transcript_disagrees?: boolean;
  /** The additive score component contributed by the duration signal, banded by
   *  |candidate - book| / book: <5% -> +20, <10% -> +15, <20% -> +10,
   *  >50% -> -10, >100% -> -20. Zero when either side lacks a duration.
   *
   *  The backend has always serialized this (`duration_score`); it was simply
   *  never declared here, so nothing could read it.
   *
   *  NOTE: this is a signal SUMMARY, not a contribution to `score`. The duration
   *  signal reaches `score` as a MULTIPLIER (durationScoreMultiplier), while this
   *  field is the separate additive band above. Do not add it to anything -- use
   *  `score_breakdown` for the actual derivation. */
  duration_score?: number;
  /** True when duration_delta_sec exceeds 600s. Makes the threshold the review
   *  UI already draws a warning chip at explicit in the payload rather than
   *  re-derived on the client. */
  duration_mismatch?: boolean;
  /** The ordered derivation of `score`, for the evidence panel. Replaying the
   *  steps reproduces `score`; the backend asserts this as a property over the
   *  real search path rather than trusting it.
   *
   *  Shaped as a WATERFALL, not as weights, because the metadata pipeline is
   *  `(base x factors) + terms` and can be REPLACED outright by an LLM rerank or
   *  a direct ASIN match. A multiplicative factor has no share of a total, so
   *  there is nothing here to drive a stacked contribution bar -- attempting one
   *  would render segments that sum to nothing meaningful while looking
   *  complete. See docs/evidence-panel-audit.md.
   *
   *  Absent when the candidate came from a path that records no derivation;
   *  absence means "not recorded", never "the score was zero". */
  score_breakdown?: MetadataScoreBreakdown;
  /** Audible category ladder node names, e.g. "Science Fiction". Audible-sourced
   *  candidates only; applied as book_tags on apply. */
  category_tags?: string[];
  /** Set by the per-book search (search-metadata) when the candidate disagrees
   *  with the book as it is now. Absent when nothing disagrees. */
  apply_check?: CandidateApplyCheck;
}

/** What the single-book search found wrong with a candidate before it is
 *  applied. A book's cached candidates survive an ASIN change, so a kept
 *  candidate can name another ASIN than the book carries, or carry none and
 *  have been fetched for an ASIN the book no longer has. */
export interface CandidateApplyCheck {
  /** The candidate names an ASIN and the book carries another. The apply is
   *  refused (409, reason asin_conflict) unless the user overrides it. */
  asin_conflict?: boolean;
  /** The candidate was fetched for an ASIN the book no longer carries. A
   *  warning only: the apply is not refused. */
  identity_stale?: boolean;
  /** The owner rejected this candidate for this book. The apply is refused
   *  (409, reason owner_rejected) with no override: un-reject it first. */
  owner_rejected?: boolean;
  /** The book's ASIN the check ran against: the value an override sends back. */
  book_asin?: string;
  detail?: string;
}

/** The 409 an apply-metadata answers for a conflicting candidate without an
 *  override for the book's current ASIN. */
export interface AsinConflictRefusal {
  bookAsin: string;
  candidateAsin: string;
  detail: string;
}

/** asinConflictOf returns the refusal behind err when it is apply-metadata's
 *  asin_conflict 409, else null. */
export function asinConflictOf(err: unknown): AsinConflictRefusal | null {
  if (!(err instanceof ApiError) || err.status !== 409) return null;
  const data = (err.data ?? {}) as {
    reason?: string;
    book_asin?: string;
    candidate_asin?: string;
    detail?: string;
  };
  if (data.reason !== 'asin_conflict' || !data.book_asin) return null;
  return {
    bookAsin: data.book_asin,
    candidateAsin: data.candidate_asin ?? '',
    detail: data.detail ?? '',
  };
}

export interface SearchMetadataResponse {
  results: MetadataCandidate[];
  query: string;
  /** The series name the server asked instead of the title: the title box was
   *  empty, or the title found nothing. Absent for a search by title. */
  searched_series?: string;
  sources_tried?: string[];
  sources_failed?: Record<string, string>;
  /** METADATA-CACHED-MATCHER: true when the response came from the
   *  persistent metadata_cache:<id> Pebble row rather than a fresh
   *  source chain run. */
  from_cache?: boolean;
  /** True when the cache row is within MetadataCacheTTL (30 days). */
  is_fresh?: boolean;
  /** When the cache row was written. */
  fetched_at?: string;
}

/**
 * Present on a single-book apply, fetch or write-back answered 202: the
 * library scan was reading this book, so the server queued the change as a
 * metadata.apply-when-scanned operation that runs as soon as the scan moves
 * on. It is information, not a warning or an error: nothing was refused.
 * `message` says so in words fit for an info toast.
 */
export interface QueuedBehindScan {
  queued?: boolean;
  operation_id?: string;
}

/**
 * `review_only` is set when the only match came from a review-only source
 * (Open Library, Google Books): a match was found and left for review, the
 * book is unchanged, and `message` says so in words fit for an info toast.
 */
export async function fetchBookMetadata(
  bookId: string
): Promise<
  { message: string; book: Book; source: string; review_only?: boolean } & QueuedBehindScan
> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/fetch-metadata`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch metadata');
  }
  const body = await response.json();
  return body.data;
}

export async function searchMetadataForBook(
  bookId: string,
  query?: string,
  author?: string,
  narrator?: string,
  series?: string,
  useRerank?: boolean,
  // METADATA-CACHED-MATCHER: pass refresh=true to bypass the persistent
  // cache and force a fresh fetch chain. Default false (use cache).
  refresh?: boolean,
  // browse: a free search by what was typed (the Candidates view's "Search
  // again"): an empty query stays empty instead of becoming the book's title,
  // the local author catalog answers first, and nothing is dropped for a low
  // score. catalogOnly (with browse) answers from the catalog alone, at once.
  opts?: { browse?: boolean; catalogOnly?: boolean; seriesOnly?: boolean }
): Promise<SearchMetadataResponse> {
  const body: {
    query: string;
    author?: string;
    narrator?: string;
    series?: string;
    use_rerank?: boolean;
    browse?: boolean;
    series_only?: boolean;
    catalog_only?: boolean;
  } = { query: query || '' };
  if (author) body.author = author;
  if (narrator) body.narrator = narrator;
  if (series) body.series = series;
  if (useRerank) body.use_rerank = true;
  if (opts?.browse) body.browse = true;
  if (opts?.browse && opts.seriesOnly) body.series_only = true;
  if (opts?.browse && opts.catalogOnly) body.catalog_only = true;
  const url = refresh
    ? `${API_BASE}/audiobooks/${bookId}/search-metadata?refresh=true`
    : `${API_BASE}/audiobooks/${bookId}/search-metadata`;
  const response = await apiFetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to search metadata');
  }
  const responseBody = await response.json();
  return responseBody.data;
}

/**
 * Applies candidate to the book. A candidate whose ASIN conflicts with the
 * book's is refused with an ApiError (409, reason asin_conflict; read it with
 * asinConflictOf) unless overrideAsinConflict is the book's current ASIN: the
 * value the user was shown the conflict against (apply_check.book_asin, or the
 * refusal's bookAsin) and confirmed applying over.
 */
export async function applyMetadataCandidate(
  bookId: string,
  candidate: MetadataCandidate,
  fields?: string[],
  writeBack?: boolean,
  overrideAsinConflict?: string,
  // background: the server answers 202 at once with the operation_id of the
  // durable metadata.apply-when-scanned op that runs the apply, instead of
  // holding the request open for it. Poll that op for the outcome. A server
  // with no op to hand it to applies inline and answers 200 as before.
  opts?: { background?: boolean }
): Promise<
  { message: string; book: Book; source: string; background?: boolean } & QueuedBehindScan
> {
  // apply_check is the search's verdict on the candidate, not part of it.
  const plain: MetadataCandidate = { ...candidate };
  delete plain.apply_check;
  const payload: {
    candidate: MetadataCandidate;
    fields: string[];
    write_back?: boolean;
    override_asin_conflict?: string;
    background?: boolean;
  } = {
    candidate: plain,
    fields: fields || [],
  };
  if (opts?.background) {
    payload.background = true;
  }
  if (writeBack !== undefined) {
    payload.write_back = writeBack;
  }
  if (overrideAsinConflict) {
    payload.override_asin_conflict = overrideAsinConflict;
  }
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/apply-metadata`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to apply metadata');
  }
  const body = await response.json();
  return body.data;
}

/**
 * Un-rejects one candidate for one book (POST /metadata/unreject-candidate):
 * the owner's way back from a rejection, by book and candidate alone.
 * `unrejected` is false when no rejection matched the candidate.
 * `still_rejected` is true when another rejection still refuses the candidate
 * after this one was removed: a rejection under another source that shares
 * its ISBN, or an older title-wide rejection of its source and title. The
 * owner must undo that one too before the candidate can be applied.
 */
export async function unrejectCandidate(
  bookId: string,
  candidate: MetadataCandidate
): Promise<{ unrejected: boolean; still_rejected: boolean }> {
  const response = await apiFetch(`${API_BASE}/metadata/unreject-candidate`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ book_id: bookId, candidate }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to undo the rejection');
  }
  const body = await response.json();
  return body.data;
}

export async function markNoMatch(bookId: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/mark-no-match`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to mark as no match');
  }
}

export interface WriteBackMetadataResponse extends QueuedBehindScan {
  message: string;
  written_count: number;
}

export interface BatchWriteBackError {
  book_id: string;
  error: string;
}

export interface BatchWriteBackResponse {
  operation_id: string;
  message?: string;
  book_count?: number;
  written?: number;
  written_files?: number;
  renamed?: number;
  organized?: number;
  failed?: number;
  errors?: BatchWriteBackError[];
}

export async function writeBackMetadata(
  bookId: string,
  segmentIds?: string[]
): Promise<WriteBackMetadataResponse> {
  const options: RequestInit = { method: 'POST' };
  if (segmentIds && segmentIds.length > 0) {
    options.headers = { 'Content-Type': 'application/json' };
    options.body = JSON.stringify({ segment_ids: segmentIds });
  }
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/write-back`, options);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to write metadata to files');
  }
  const body = await response.json();
  return body.data;
}

export async function batchWriteBackMetadata(
  bookIds: string[],
  organize = false,
  force = false
): Promise<BatchWriteBackResponse> {
  const response = await apiFetch(`${API_BASE}/audiobooks/batch-write-back`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ book_ids: bookIds, organize, force }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to write metadata to files');
  }
  const body = await response.json();
  // Server returns operation_id at top level; data key carries legacy fields.
  return { ...body.data, operation_id: body.data?.operation_id ?? body.operation_id };
}

// Bulk write-back (async operation for all/filtered books)
export interface BulkWriteBackFilter {
  library_state?: string;
  author_id?: string;
  series_id?: string;
}

export interface BulkWriteBackRequest {
  filter?: BulkWriteBackFilter;
  dry_run?: boolean;
  rename?: boolean;
}

export interface BulkWriteBackResponse {
  operation_id?: string;
  estimated_books: number;
  dry_run?: boolean;
  message?: string;
}

export async function bulkWriteBackMetadata(
  options: BulkWriteBackRequest = {}
): Promise<BulkWriteBackResponse> {
  const response = await apiFetch(`${API_BASE}/audiobooks/bulk-write-back`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(options),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to start bulk write-back');
  }
  const body = await response.json();
  return body.data;
}

// Extract track info from filenames
export interface ExtractTrackInfoResponse {
  updated: number;
  total: number;
  segments: BookSegment[];
}

export async function extractTrackInfo(bookId: string): Promise<ExtractTrackInfoResponse> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/extract-track-info`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to extract track info');
  }
  const body = await response.json();
  return body.data;
}

// File Relocation
export interface RelocateRequest {
  segment_id?: string;
  new_path?: string;
  folder_path?: string;
}

export interface RelocateResult {
  updated: number;
  errors?: string[];
}

export async function relocateBookFiles(
  bookId: string,
  req: RelocateRequest
): Promise<RelocateResult> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/relocate`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to relocate files');
  }
  const body = await response.json();
  return body.data;
}

export async function testMetadataSource(
  sourceId: string,
  apiKey: string
): Promise<{ success: boolean; message?: string; error?: string }> {
  const response = await apiFetch(`${API_BASE}/metadata-sources/test`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ source_id: sourceId, api_key: apiKey }),
  });
  const body = await response.json();
  return body.data;
}

// Tests the saved AI servers: a probe of each, then one real parse. A failed
// test resolves with success=false and the reason in message.
export async function testAIConnection(): Promise<{ success: boolean; message: string }> {
  const response = await apiFetch(`${API_BASE}/ai/test-connection`, { method: 'POST' });
  if (!response.ok) throw await buildApiError(response, 'Connection test failed');
  const body = await response.json();
  return body.data;
}

export async function parseAudiobookWithAI(
  bookId: string
): Promise<{ message: string; book: Book; confidence: string }> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/parse-with-ai`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to parse audiobook with AI');
  }
  const body = await response.json();
  return body.data;
}

// Filesystem browsing is core's library browse route since the F7-09 flip:
// services/libraryBrowse. The folder exclusions stay books' routes.
export async function excludeFilesystemPath(
  path: string,
  reason?: string
): Promise<{ excluded: boolean; path: string; reason?: string }> {
  const response = await apiFetch(`${API_BASE}/filesystem/exclude`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ path, reason }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to exclude path');
  }
  const body = await response.json();
  return body.data;
}

export async function includeFilesystemPath(path: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/filesystem/exclude`, {
    method: 'DELETE',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ path }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to remove exclusion');
  }
}

/**
 * One backup archive. Backups are core's since the F8-04a flip: the list, create,
 * restore and delete calls go through services/coreBackups (/api/core/v1/backups*),
 * whose catalogue entry this is (`id` names it in every call, `name` is the file).
 */
export type BackupInfo = BackupArchive;

// Blocked Hashes Management
export interface BlockedHash {
  hash: string;
  reason: string;
  created_at: string;
}

export interface BlockedHashesResponse {
  items: BlockedHash[];
  total: number;
}

export async function getBlockedHashes(): Promise<BlockedHashesResponse> {
  const response = await apiFetch(`${API_BASE}/blocked-hashes`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch blocked hashes');
  }
  const body = await response.json();
  return body.data;
}

export async function addBlockedHash(
  hash: string,
  reason: string
): Promise<{ message: string; hash: string; reason: string }> {
  const response = await apiFetch(`${API_BASE}/blocked-hashes`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ hash, reason }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to add blocked hash');
  }
  const body = await response.json();
  return body.data;
}

export async function removeBlockedHash(hash: string): Promise<{ message: string; hash: string }> {
  const response = await apiFetch(`${API_BASE}/blocked-hashes/${hash}`, {
    method: 'DELETE',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to remove blocked hash');
  }
  const body = await response.json();
  return body.data;
}

// Metadata History
export interface MetadataChangeRecord {
  id: number;
  book_id: string;
  field: string;
  previous_value?: string;
  new_value?: string;
  change_type: string;
  source?: string;
  changed_at: string;
  /** Who made the change; only sent to people who may edit books, and only since 2026-12-30. */
  by?: { user_id: string; name: string; via?: string };
}

export async function getBookMetadataHistory(bookId: string): Promise<MetadataChangeRecord[]> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/metadata-history`);
  if (!response.ok) throw await buildApiError(response, 'Failed to fetch metadata history');
  return unwrapData<{ items?: MetadataChangeRecord[] }>(await response.json()).items ?? [];
}

export async function undoLastApply(
  bookId: string
): Promise<{ message: string; undone_fields: string[] }> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/undo-last-apply`, {
    method: 'POST',
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to undo last apply');
  return unwrapData(await response.json());
}

export async function undoMetadataChange(
  bookId: string,
  field: string
): Promise<{ message: string }> {
  const response = await apiFetch(
    `${API_BASE}/audiobooks/${bookId}/metadata-history/${field}/undo`,
    {
      method: 'POST',
    }
  );
  if (!response.ok) throw await buildApiError(response, 'Failed to undo change');
  return unwrapData(await response.json());
}

// Batch metadata candidate types and functions

/** A current author the match does not name (server: metafetch.OtherAuthor). */
export interface OtherAuthor {
  id: number;
  name: string;
  /**
   * Why applying the match from its own card drops this author by itself.
   * Absent: they stay beside the match's author unless `drop_author_ids` names them.
   */
  drops?: 'narrator' | 'title' | 'not_a_name';
  /** Credited far more often as a narrator than as an author. */
  narrator?: boolean;
}

export interface CandidateBookInfo {
  id: string;
  title: string;
  author: string;
  /** The author could not be read, so an empty `author` does not mean the book has none. */
  author_unread?: boolean;
  /** The book's current authors the match does not name, and what an apply does with each. */
  other_authors?: OtherAuthor[];
  file_path: string;
  itunes_path?: string;
  cover_url?: string;
  format?: string;
  // Canonical runtime when complete (sum over the book's files); absent when
  // partial or unknown. runtime_status says which.
  duration_seconds?: number;
  runtime_status?: 'complete' | 'book_aggregate' | 'partial' | 'unknown';
  runtime_files_known?: number;
  runtime_files_counted?: number;
  /** Every file of the book is marked missing: there is no audio behind it. */
  all_files_missing?: boolean;
  // Known-file sum of a PARTIAL runtime: a lower bound, not the book's length.
  runtime_lower_bound_seconds?: number;
  // The most a PARTIAL runtime can be, from the files' total size; absent when
  // no estimate is possible. A candidate longer than this cannot be the book.
  runtime_upper_bound_seconds?: number;
  file_size_bytes?: number;
  // Book's current language (ISO code or full name). Used by
  // the review dialog's language filter to hide candidates
  // whose language disagrees with the book's. Empty means
  // "unknown" — filter is a no-op for that row.
  language?: string;
  // Whisper-parsed title from the book's audio intro. Non-empty means
  // transcription data was available when candidates were scored.
  // Lets the review dialog filter to "only books with transcription data".
  transcribed_title?: string;
  /**
   * Book.Duration as stored, NOT the canonical runtime. Served only on the
   * review list's unreviewable bucket, whose rows are built without reading
   * the book's files, so no canonical runtime exists for them.
   */
  stored_duration_seconds?: number;
  /** The book's current values, for the review cards' book-info block. */
  narrator?: string;
  series?: string;
  series_position?: string;
  asin?: string;
  isbn?: string;
  /**
   * How many book_file rows the book has. Absent when the row was built
   * without reading files (the unreviewable bucket): unknown, not zero.
   */
  file_count?: number;
}

/**
 * Statuses of the review list's unreviewable bucket
 * (`GET /metadata/cache/review?bucket=unreviewable`). Each names the summary
 * counter the row is counted under: `no_candidates` ->
 * `unreviewable_by_cause.no_candidates`, `resolved_no_candidates` ->
 * `resolved_no_candidates`, `decode_error` -> `errors`, `identity_stale` ->
 * `unreviewable_by_cause.identity_stale` (nobody has ruled on the book and its
 * cached candidates were fetched for a title or author it no longer has; the
 * candidate fetch replaces them).
 */
export type UnreviewableStatus =
  | 'no_candidates'
  | 'resolved_no_candidates'
  | 'decode_error'
  | 'identity_stale'
  // The book is outside the Library's default view (trashed, quarantined, not
  // the primary version): its own chip, never counted in `unreviewable`.
  | 'outside_view';

export interface CandidateResult {
  book: CandidateBookInfo;
  candidate?: MetadataCandidate;
  /**
   * Server hash of `candidate` (metafetch.CandidateHash), served by the cache
   * review list. A single-row Apply echoes it in its pin so the server can
   * tell the reviewed record from any other. Absent on non-cache paths.
   */
  candidate_hash?: string;
  /**
   * The owner rejected `candidate` for this book (cache review list). A
   * rejected candidate is never applied, by any button or path: the server
   * refuses it as `owner_rejected` whatever pin is sent. Un-reject it to
   * apply it.
   */
  owner_rejected?: boolean;
  status:
    | 'matched'
    | 'no_match'
    | 'error'
    | 'rejected'
    | 'applied'
    /** A candidate fetch did not search the book (marked no match, no usable title). */
    | 'skipped'
    /** The book's fallback lookup was put off (budget spent, provider held); a later run asks again. */
    | 'deferred'
    | UnreviewableStatus;
  /**
   * The book's raw metadata_review_status ('' or absent when nobody has ruled
   * on it). Served on the unreviewable bucket, where `status` names the bucket.
   */
  review_status?: string;
  error_message?: string;
  /** When the cached candidate was written. Absent on paths not served from cache. */
  fetched_at?: string;
  /**
   * Whether `fetched_at` is inside the server's 30-day cache TTL. Absent rather
   * than false when the row has no age: "unknown" and "stale" are different
   * claims, and only one of them should put a warning in front of a reviewer.
   */
  is_fresh?: boolean;
  /**
   * Whether the server's summary counts this row in `stale`: past the TTL AND
   * a refetch would search it (not owner-marked no match, has a usable search
   * title). Computed by the same server predicate as the count and the
   * {stale: true} refetch set, so the stale chip lists exactly these rows.
   * Not the negation of is_fresh. Absent when the row has no age.
   */
  stale?: boolean;
  /**
   * Set (cache review list) when a fallback provider's last lookup for the
   * book -- Open Library or Google Books, asked when the chain had no usable
   * candidate -- was deferred: Google's daily budget spent, a throttle hold,
   * or a passing failure. The book waits for a later run.
   */
  fallback_deferred?: boolean;
  /**
   * Chain sources (display names, sorted) the book's cache row still owes an
   * answer that will be asked again on a backoff: the source failed (a timeout,
   * a 5xx) in the run that found the row's candidates. Cache review list only;
   * absent when none.
   */
  owed_pending?: string[];
  /**
   * Chain sources the row used all its asks on and is left alone for, until an
   * owner retry (a forced refetch) or the row's refetch after its 30-day TTL
   * starts the schedule over. Absent when none.
   */
  owed_exhausted?: string[];
}

export interface BatchFetchRequest {
  book_ids?: string[];
  selection?: {
    book_ids?: string[];
    filter?: {
      search?: string;
      library_state?: string;
      tag?: string;
      only_unmatched?: boolean;
    };
  };
  only_unmatched?: boolean;
  /**
   * Re-ask the providers even when the candidate cache already has an answer
   * for the book's current title/author (fresh candidates, or a durable
   * "providers have nothing" verdict). Without it those books are served from
   * the cache and cost no provider call -- which for a book with no candidates
   * means nothing changes. Books marked no-match are skipped either way.
   */
  force?: boolean;
  /**
   * With no book_ids and no selection: refetch every book the review summary
   * counts as `stale`, resolved on the server with the same predicate as that
   * count (handlers.StaleCachedBookIDs). Implies force.
   */
  stale?: boolean;
  /**
   * "Search again" on ONE book: a person is waiting on it, so its lookups may
   * use the Google Books quota background work leaves reserved. The server
   * honors it only with exactly one book_ids entry.
   */
  interactive?: boolean;
}

/**
 * What `POST /metadata/batch-fetch-candidates` returns INSIDE the `{data:...}`
 * envelope. Written against the handler
 * (`internal/server/metadata_batch_candidates.go`) rather than against what the
 * callers happened to read, because the previous flat declaration here was the
 * reason the missing envelope hop went unnoticed by the type checker.
 *
 * Every success is one shape (server `batchFetchStartResponse`), so each path
 * carries every field below; the web type keeps most of them optional because
 * older servers and the test doubles omit some:
 *  - started       -> `operation_id` (non-empty), `total_books`, `book_count`
 *  - nothing to do -> `operation_id: ""`, `book_count: 0`, `message`
 *  - all skipped   -> `operation_id: ""`, `book_count: 0`, `skipped` and/or
 *                     `retired_skipped`, `message`
 *
 * `operation_id` is always present and is the EMPTY STRING, not absent, when
 * the server declined to start — which is why callers may keep testing it for
 * falsiness to mean "nothing was enqueued".
 */
export interface BatchFetchStartResponse {
  /** Empty string when the server declined to start. Non-empty means enqueued. */
  operation_id: string;
  message?: string;
  /** Book count on the STARTED path. Same value as book_count there. */
  total_books?: number;
  /** Books the started op will fetch; 0 on the "nothing to do" paths. */
  book_count?: number;
  /** Books left out because they are already in a running fetch. */
  skipped?: number;
  /**
   * Books left out because they are retired (in the trash, or merged into
   * another book). Counted apart from `skipped`. Not set on a single-book
   * "Search again", which is never filtered.
   */
  retired_skipped?: number;
}

export async function batchFetchCandidates(
  req: BatchFetchRequest
): Promise<BatchFetchStartResponse> {
  const response = await apiFetch(`${API_BASE}/metadata/batch-fetch-candidates`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to start batch fetch');
  // The backend wraps every success in `{data: ...}` (internal/httputil/respond.go).
  // Omitting this hop left `operation_id` permanently undefined, so every
  // successful fetch took the callers' "already being fetched" branch.
  const body = await response.json();
  return body.data ?? body;
}

// CachedMetadataEntry is one row from GET /audiobooks/metadata/cached.
//
// This comment used to claim the list was "the source of truth for the Review
// popup", rendering it "without a second round-trip". Neither half was true by
// 2026-09-09: ReviewWorkspace never calls listCachedCandidates at all — it
// loads its own data through getCachedReviewResults below — and the sole
// caller of this function reads `total` and discards every field of every row.
// ("pages its own data" is what this said first, and that was wrong in a
// misleading direction; since 02-PR19 useMetadataLane calls it only with `ids`,
// for the full rows of the page it is showing.)
// The wide row shape is kept because it is a public response contract, but do
// not treat this comment as a reason to fetch rows you do not read.
export interface CachedMetadataEntry {
  book_id: string;
  title: string;
  fetched_at: string;
  candidate_count: number;
  is_fresh: boolean;
  review_status: '' | 'pending' | 'matched' | 'no_match' | 'audio_confirmed' | 'auto_filled';
}

// listCachedCandidates returns the list of books that have a cached
// metadata-candidate set, optionally filtered by review status.
// METADATA-CACHED-MATCHER (replaced the old pending-review endpoint).
//
// `limit` caps the number of ROWS returned; it does not affect `total`, which
// the server reports as the size of the filtered set either way (see
// internal/server/handlers/metadata_cache.go, "Filter first, then paginate").
// So a caller that only needs the count should pass limit=1 rather than
// omitting it: omitting it means limit=0, which the server reads as "return
// all rows" — 40,485 of them in a 7.35 MB body as of 2026-09-09.
export async function listCachedCandidates(
  status?: 'pending' | 'matched',
  limit?: number
): Promise<{ entries: CachedMetadataEntry[]; total: number }> {
  const params = new URLSearchParams();
  if (status) params.set('status', status);
  if (limit != null) params.set('limit', String(limit));
  const qs = params.toString() ? `?${params.toString()}` : '';
  const response = await apiFetch(`${API_BASE}/audiobooks/metadata/cached${qs}`);
  if (!response.ok) throw await buildApiError(response, 'Failed to list cached candidates');
  const data = await response.json();
  return data.data ?? data;
}

/**
 * Which rows a review query lists (the `bucket` of view=page). 'reviewable'
 * (the default) is the review queue; 'unreviewable' is the books the summary
 * counts but the queue cannot hold (no candidate stored, or one that will not
 * decode). The selection check (checkReviewSelection) additionally takes 'any',
 * both buckets narrowed by the Title only, which view=page refuses.
 */
export type ReviewBucket = 'reviewable' | 'unreviewable';

/**
 * getCachedReviewResults fetches the full rows (candidate description,
 * score_breakdown, category_tags) of just the books in `ids`, from the
 * persistent metadata cache. It is the Review > Metadata lane's detail fetch:
 * view=page serves lean rows, and the lane asks for the full ones of the books
 * it is showing. A book that is not in the review set is absent from `results`.
 *
 * It is the listing without a `view`, which the server still answers with
 * `ids`. The listing's own paging (limit, offset, all) and its bucket have no
 * caller, so they are not parameters; the page of rows is getReviewPage, and
 * the full-index view of this endpoint is retired (410 Gone, `view=index`).
 */
export async function getCachedReviewResults(ids: string[]): Promise<{
  results: CandidateResult[];
  total_count: number;
  /**
   * True when `results` is not the whole reviewable set -- rows exist before
   * `offset` or after the page. Same meaning as `truncated` on
   * GET /operations/timeline. `total_count` is always the size of the whole set.
   */
  truncated?: boolean;
  /**
   * The page size the server actually applied: the caller's positive `limit`,
   * the default page size when none was sent, or 0 when `all=true` returned
   * everything.
   */
  limit?: number;
  matched: number;
  no_match: number;
  errors: number;
  total_applied?: number;
  /**
   * Cache entries that exist but cannot be reviewed: the book no longer
   * resolves, or no candidate was ever stored. Reported so the gap between what
   * the cache holds and what a reviewer can act on is visible, rather than
   * being inferred from two counts that used to disagree by thousands.
   */
  unreviewable?: number;
  /**
   * Reviewable rows whose cached candidate is past the server's TTL. They are
   * still returned -- staleness is informational -- but a reviewer applying
   * month-old metadata should be told how much of it is old.
   */
  stale?: number;
  /**
   * Rows whose last fallback lookup was deferred (each row carries
   * `fallback_deferred`), counted over every non-orphaned row like `stale`.
   */
  deferred?: number;
  /**
   * The same total, split by what actually caused each row to drop out. The
   * causes need opposite remedies -- an orphaned row can only be reaped, a
   * candidateless one can be refetched -- so the bare total cannot tell a
   * reader what to do about it.
   */
  unreviewable_by_cause?: {
    orphaned: number;
    no_candidates: number;
    decode_errors: number;
    /** Live book reads that failed on this request (a store fault, not a gone book). */
    book_read_errors?: number;
    /**
     * Pending books retitled or re-credited after their candidates were
     * fetched (the cache row is marked stale). Not offered for review; the
     * candidate fetch replaces them. Absent from an older server.
     */
    identity_stale?: number;
  };
  /**
   * Books already matched or marked no-match whose stored candidate is gone.
   * These were counted inside `unreviewable` until 2026-09-08, which reported
   * settled work as a permanent backlog: an empty refetch used to overwrite a
   * book's candidates while leaving its verdict intact, and a row with a
   * verdict and no candidate is indistinguishable from a never-fetched one
   * unless the server says so.
   */
  resolved_no_candidates?: number;
  /**
   * The server's bulk apply fail-safe (setting bulk_apply_max_items, applycap).
   * The review page refuses an Apply selected larger than this up front rather
   * than chunking around it.
   */
  bulk_apply_max_items?: number;
  /** Identification state counts (02-PR4); absent from an older server. */
  ident_counts?: IdentCounts;
}> {
  const params = new URLSearchParams({ ids: ids.join(',') });
  const response = await apiFetch(`${API_BASE}/audiobooks/metadata/cache/review?${params}`, {
    timeoutMs: CACHED_REVIEW_TIMEOUT_MS,
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to load cached review results');
  const data = await response.json();
  return data.data ?? data;
}

/** A chip view of the review query (the lane's ChipFilter). */
export type ReviewChip =
  | 'matched'
  | 'no_match'
  | 'total'
  | 'errors'
  | 'no_candidates'
  | 'resolved_no_candidates'
  | 'identity_stale'
  | 'stale'
  | 'deferred'
  | 'outside_view'
  | 'failed_search'
  | 'failed_apply'
  | 'failed_files'
  /** Books whose last apply broke while it ran (not gate refusals). */
  | 'apply_stuck';

/**
 * The filter half of a view=page request: everything that decides WHICH rows
 * match and in what order, none of which page they are cut into. Booleans are
 * sent only when true and min_confidence only when above zero, which is what
 * the server defaults to, so the request carries exactly the filters that
 * change something.
 */
export interface ReviewQueryParams {
  /** The Title box, in the Library search grammar. */
  q?: string;
  /** A provider id (the server's provider ids: audible, google_books, openlibrary, ...). */
  source?: string;
  /** A percentage of the candidate score; matched rows only. */
  min_confidence?: number;
  hide_applied?: boolean;
  hide_rejected?: boolean;
  hide_skipped?: boolean;
  hide_no_match?: boolean;
  hide_runtime?: boolean;
  match_language?: boolean;
  has_transcription?: boolean;
  transcription_matched?: boolean;
  transcription_runtime_flagged?: boolean;
  hide_multi_book?: boolean;
  /** Books pulled out of a multi-book group (only read with hide_multi_book). */
  ungrouped?: string[];
  /** The lane's client-only skipped books (only read with hide_skipped / hide_rejected). */
  skipped?: string[];
  /**
   * Books with an apply in flight: counted as applied (read with hide_applied /
   * hide_skipped / hide_rejected), so the page refills as soon as an apply is
   * queued rather than when its op ends.
   */
  applying?: string[];
  /** A chip view; it pauses every filter but q. */
  chip?: ReviewChip;
  /**
   * 'actionable': only matches that still need a decision, the list the unified
   * review queue shows and GET /review/summary counts. Not with chip or bucket.
   */
  preset?: 'actionable';
  bucket?: ReviewBucket;
  sort?: 'title' | 'confidence';
}

/** A view=page request: the filters plus the page cut from the result. */
export interface ReviewPageParams extends ReviewQueryParams {
  limit?: number;
  offset?: number;
}

/**
 * The rail's counts, from the same evaluation as the page. `total` is the
 * whole reviewable set (not the filtered one), `sources` the provider counts
 * over every reviewable row, and `runtime_hidden` the rows the runtime switch
 * hid from THIS list.
 */
export interface ReviewFacets {
  matched: number;
  no_match: number;
  total: number;
  total_applied?: number;
  errors: number;
  stale: number;
  deferred?: number;
  resolved_no_candidates?: number;
  unreviewable: number;
  unreviewable_by_cause?: {
    orphaned: number;
    no_candidates: number;
    decode_errors: number;
    book_read_errors?: number;
    /** Retitled since their search (02-PR5b); optional so an older server parses. */
    identity_stale?: number;
  };
  /** Rows whose book is outside the Library's default view; absent from an older server. */
  outside_view?: number;
  /** In-scope books whose latest outcome in a stage group failed; absent from an older server. */
  failed?: Partial<Record<'search' | 'apply' | 'files', number>>;
  sources: Record<string, number>;
  runtime_hidden: number;
  /** Pending rows left out because the book's files are several whole books; absent from an older server. */
  several_books_hidden?: number;
  /** Identification state counts (02-PR4); absent from an older server. */
  ident_counts?: IdentCounts;
}

/**
 * The identification index's counts over the Library's default view (primary
 * versions; trash and quarantined books excluded), from the review summary
 * (`ident_counts`). `missing` is unasked + asked_empty, the same number the
 * Library shows for `ident:missing`. While the index is being built `ready`
 * is false and every count is 0, which must not be shown as a count.
 */
export interface IdentCounts {
  unasked: number;
  asked_empty: number;
  has_candidates: number;
  applied: number;
  held: number;
  missing: number;
  ready: boolean;
}

export interface ReviewPageResponse {
  /** Index rows (no candidate description, score_breakdown or category_tags). */
  results: CandidateResult[];
  /** The size of the filtered list, not of this page. */
  total_count: number;
  offset: number;
  limit: number;
  truncated?: boolean;
  /** Names the snapshot the list was cut from; an ids list is valid only for the generation it came with. */
  generation: string;
  facets: ReviewFacets;
  /**
   * The server's bulk apply fail-safe (setting bulk_apply_max_items, applycap):
   * the most books one apply request may carry. Sent with every page so the
   * lane needs no settings permission to learn it; absent from an older server.
   */
  bulk_apply_max_items?: number;
  /**
   * True when the server could not read the owner's rejections for this page:
   * no row carries owner_rejected, so a row without the badge is not known to
   * be one the owner never rejected. The page says so.
   */
  owner_rejections_unavailable?: boolean;
}

export interface ReviewMatchingIds {
  ids: string[];
  total: number;
  generation: string;
  /**
   * The server's bulk apply cap, as in a page. Sent with every id list so a
   * "select all N" holds the limit the server enforces now; absent from an
   * older server.
   */
  bulk_apply_max_items?: number;
  /**
   * Asked for with `pins`: book id to the pin of the candidate the list shows
   * for it (no origin; the lane sets 'review_bulk'), for every listed book
   * that has a candidate. Absent when not asked for or when pins_omitted.
   */
  pins?: Record<string, Omit<CandidatePin, 'origin'>>;
  /** The list is longer than the bulk apply cap, so no pins were sent. */
  pins_omitted?: boolean;
}

function reviewQueryString(
  params: Omit<ReviewPageParams, 'bucket'> & { bucket?: ReviewBucket | 'any' },
  extra: Record<string, string> = {}
): string {
  const out = new URLSearchParams({ view: 'page', ...extra });
  const text = (k: string, v: string | undefined) => {
    if (v) out.set(k, v);
  };
  const flag = (k: string, v: boolean | undefined) => {
    if (v) out.set(k, 'true');
  };
  text('q', params.q);
  text('source', params.source);
  if (params.min_confidence !== undefined && params.min_confidence > 0) {
    out.set('min_confidence', String(params.min_confidence));
  }
  flag('hide_applied', params.hide_applied);
  flag('hide_rejected', params.hide_rejected);
  flag('hide_skipped', params.hide_skipped);
  flag('hide_no_match', params.hide_no_match);
  flag('hide_runtime', params.hide_runtime);
  flag('match_language', params.match_language);
  flag('has_transcription', params.has_transcription);
  flag('transcription_matched', params.transcription_matched);
  flag('transcription_runtime_flagged', params.transcription_runtime_flagged);
  flag('hide_multi_book', params.hide_multi_book);
  if (params.ungrouped?.length) out.set('ungrouped', params.ungrouped.join(','));
  if (params.skipped?.length) out.set('skipped', params.skipped.join(','));
  if (params.applying?.length) out.set('applying', params.applying.join(','));
  text('chip', params.chip);
  text('preset', params.preset);
  if (params.bucket && params.bucket !== 'reviewable') out.set('bucket', params.bucket);
  text('sort', params.sort);
  if (params.limit !== undefined) out.set('limit', String(params.limit));
  if (params.offset !== undefined) out.set('offset', String(params.offset));
  return out.toString();
}

/**
 * One page of the server-side review query (view=page): the rows
 * [offset, offset+limit) of the filtered list, the filtered total, the rail's
 * facet counts and the snapshot generation, from one evaluation. Rows are
 * index rows; the page fetches full rows for what it shows with
 * getCachedReviewResults's `ids`. A 400 carries the server's message (a bad
 * Title pattern, a refused limit); an aborted `signal` rejects with an
 * AbortError.
 */
export async function getReviewPage(
  params: ReviewPageParams,
  signal?: AbortSignal
): Promise<ReviewPageResponse> {
  const response = await apiFetch(
    `${API_BASE}/audiobooks/metadata/cache/review?${reviewQueryString(params)}`,
    { timeoutMs: CACHED_REVIEW_TIMEOUT_MS, signal }
  );
  if (!response.ok) throw await buildApiError(response, 'Failed to load the review page');
  const data = await response.json();
  return data.data ?? data;
}

/**
 * Every book id the filters match (view=page&ids=all): ids only, never rows,
 * with the generation they were listed at. "Select all N matching" uses it,
 * with `pins` so every listed book carries the candidate pin a bulk apply
 * needs (sent only while the list fits under the bulk apply cap). limit and
 * offset are not sent; the list is the whole result.
 */
export async function getReviewMatchingIds(
  params: ReviewQueryParams,
  signal?: AbortSignal,
  options: { pins?: boolean } = {}
): Promise<ReviewMatchingIds> {
  const extra: Record<string, string> = { ids: 'all' };
  if (options.pins) extra.pins = 'true';
  const response = await apiFetch(
    `${API_BASE}/audiobooks/metadata/cache/review?${reviewQueryString(params, extra)}`,
    { timeoutMs: CACHED_REVIEW_TIMEOUT_MS, signal }
  );
  if (!response.ok) throw await buildApiError(response, 'Failed to list the matching books');
  const data = await response.json();
  return data.data ?? data;
}

/** The filter of a selection check: the page's filters, minus what a check cannot read. */
export type ReviewSelectionParams = Omit<ReviewQueryParams, 'bucket' | 'chip'> & {
  /** 'any' is both buckets, narrowed by q only. Default: the reviewable bucket. */
  bucket?: ReviewBucket | 'any';
};

/**
 * Which of the checked ids a filter lists. `matching` are listed;
 * `not_matching` are books of the filter's bucket the filter does not list;
 * `unknown` are not in the bucket at all (not loaded, applied, or in the other
 * bucket). Every id sent is in exactly one, in the order sent.
 */
export interface ReviewSelectionCheck {
  matching: string[];
  not_matching: string[];
  unknown: string[];
  generation: string;
}

/**
 * Asks the server which of the selected books `params` still lists
 * (POST .../review/selection). The request and the answer are as large as the
 * selection (at most the bulk apply cap, which the server enforces with a 422),
 * never the library's id list. The lane calls it when a filter changes to drop
 * the selected books the new filter hides.
 */
export async function checkReviewSelection(
  params: ReviewSelectionParams,
  ids: string[],
  signal?: AbortSignal
): Promise<ReviewSelectionCheck> {
  const query = new URLSearchParams(reviewQueryString(params));
  query.delete('view');
  const response = await apiFetch(
    `${API_BASE}/audiobooks/metadata/cache/review/selection?${query.toString()}`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ ids }),
      timeoutMs: SELECTION_CHECK_TIMEOUT_MS,
      signal,
    }
  );
  if (!response.ok) throw await buildApiError(response, 'Failed to check the selection');
  const data = await response.json();
  return data.data ?? data;
}

// BatchApplySkip is one book that was requested but NOT applied. Reasons are
// the stable strings the backend emits: 'no_cached_candidates' (by far the
// most common — the cache entry expired between the review list being loaded
// and APPLY being clicked), 'decode_failed', 'apply_failed'.
export interface BatchApplySkip {
  book_id: string;
  reason: string;
  error?: string;
}

// BatchApplyFromCacheResult carries the per-book outcome. `applied` is the
// count the server ACTUALLY applied, which is not always the number requested;
// callers must never substitute the requested count for it.
export interface BatchApplyFromCacheResult {
  applied: number;
  applied_ids: string[];
  skipped: BatchApplySkip[];
  requested: number;
  write_back: boolean;
}

/** What the server returns when a batch apply is DISPATCHED (HTTP 202). */
export interface BatchApplyDispatch {
  op_id: string;
  requested: number;
  write_back: boolean;
}

// batchApplyFromCache STARTS a background apply of the highest-scored cached
// candidate for each book in book_ids, and returns the operation id.
//
// It no longer returns applied_ids/skipped, because at the moment it returns
// nothing has been applied yet. Applying inline held the request open for the
// whole batch — 2m0s for 250 books on production — and because Go does not kill
// a handler when the client disconnects, the browser timed out while the server
// kept working. The UI reported "session expired, nothing was applied" for a
// request that returned HTTP 200 and wrote over a thousand files.
//
// Callers poll the op, then RE-READ the review list. Server state after the op
// is the only description of what happened that cannot go stale.
/**
 * Identifies the cached candidate a reviewer was LOOKING AT when they clicked
 * an apply button on the review page (server: metafetch.CandidatePin). Owner
 * ruling 2026-09-27: EVERY review-page apply button is the owner's manual
 * apply, so every one of them pins -- the single-row Apply with origin 'row',
 * the bulk buttons (Apply selected, Apply page, Apply high confidence, group
 * Apply All) with origin 'review_bulk'. The server applies the top cached
 * candidate; a pin whose content_hash (CandidateResult.candidate_hash, served
 * by the review list) and identity fields still match it makes the apply
 * owner-reviewed (the certainty gate reports but does not refuse on its
 * certainty legs), and a pin that no longer matches -- the cache was
 * refetched after the page loaded -- is refused as stale_candidate. Scripts
 * and API callers that send no pin stay fully gated.
 */
export interface CandidatePin {
  origin: 'row' | 'review_bulk';
  content_hash: string;
  source: string;
  title: string;
  author?: string;
  asin?: string;
  isbn?: string;
  isbn10?: string;
  isbn13?: string;
  /** Current authors to replace with the match's. The server reads it from a 'row' pin only. */
  drop_author_ids?: number[];
}

/**
 * The hashless owner marker (server: CandidatePin.IsUnseenOwnerReview): a
 * review-page bulk button applied a book the lane holds no candidate hash for
 * (a selection that outlived a refresh, or a row served without a hash). The
 * apply is still owner-reviewed, on the top cached candidate as it stands,
 * with no staleness check -- there is no shown candidate to check against --
 * and it never overrides the book's "no match" mark.
 */
export interface OwnerReviewMarker {
  origin: 'review_bulk';
}

/** What a review-page apply sends per book: a candidate pin, or the marker. */
export type SeriesPin = Omit<CandidatePin, 'origin'> & {
  origin: 'series';
  book_title: string;
  series_pick: MetadataCandidate;
};
export type ApplyPin = CandidatePin | OwnerReviewMarker | SeriesPin;

/**
 * The review page's bulk-apply toggle (owner ruling 2026-09-27; server:
 * metafetch.BulkApplyModeFill / BulkApplyModeReplace). 'fill' (the default)
 * writes only into empty fields; 'replace' lets every book carrying a
 * 'review_bulk' pin overwrite filled fields, recorded in its change history as
 * an owner replace. It changes nothing for a single-row Apply (which already
 * overwrites) or for a book without an owner-review pin. Only the bulk buttons
 * send it.
 */
export type BulkApplyMode = 'fill' | 'replace';

/**
 * One chunk of a bulk apply split over several requests: the same `id` on
 * every chunk (unguessable: the server keys it per user), the `total` number
 * of books the whole apply will reach, and this chunk's `index` (a resent
 * chunk keeps its index and is not counted twice). The server enforces the
 * total a cooperating client declares: a total over the cap is refused with
 * the 422 cap body, a total that changes or chunks adding up to more with 422
 * BATCH_TOTAL_MISMATCH / BATCH_EXCEEDED. It is an accident guard, not a quota:
 * a request without a batch is checked alone.
 */
export interface ApplyBatch {
  id: string;
  total: number;
  index: number;
}

export async function batchApplyFromCache(
  bookIds: string[],
  writeBack?: boolean,
  pins?: Record<string, ApplyPin>,
  mode?: BulkApplyMode,
  batch?: ApplyBatch
): Promise<BatchApplyDispatch> {
  // dry_run:false is explicit: absent, the server enqueues a preview
  // (metadata.bulk-apply-preview) and applies nothing.
  const body: Record<string, unknown> = { book_ids: bookIds, dry_run: false };
  if (writeBack !== undefined) body.write_back = writeBack;
  if (pins && Object.keys(pins).length > 0) body.pins = pins;
  if (mode !== undefined) body.mode = mode;
  if (batch) {
    body.batch_id = batch.id;
    body.batch_total = batch.total;
    body.batch_index = batch.index;
  }
  const response = await apiFetch(`${API_BASE}/audiobooks/metadata/batch-apply-cached`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to start metadata apply');
  const data = await response.json();
  const payload = data.data ?? data;
  if (!payload?.op_id) {
    throw new Error('Server did not return an operation id for the metadata apply');
  }
  return {
    op_id: payload.op_id,
    requested: typeof payload.requested === 'number' ? payload.requested : bookIds.length,
    write_back: payload.write_back !== false,
  };
}

// pollOperationV2 polls a v2 operation until it reaches a terminal state.
//
// Separate from pollOperation, which returns the flattened legacy `Operation`
// shape. Both now read the same v2 record — pollOperation goes through
// getOperationStatus, which was retargeted at getOperationV2 when
// GET /operations/:id/status was retired — so the distinction is the response
// type, not the endpoint. This comment used to say pollOperation polled v1 and
// that a v2 id would 404 there; neither has been true since that retirement.
//
// Both pollers now share the generated isSettled. This one used to test against a
// hardcoded OP_V2_TERMINAL list that omitted 'interrupted_quiesced' — the
// status three of the four resume policies produce — so it hung on the common
// interruption just as pollOperation hung on every cancellation.
//
// `opts.signal` stops the loop: an aborted poll rejects with an AbortError
// (DOMException) instead of polling on after its caller has gone. Without it a
// poll of a long operation outlives the component that started it.
export async function pollOperationV2(
  id: string,
  onProgress?: (op: OperationV2) => void,
  intervalMs = 1000,
  opts?: { signal?: AbortSignal; requestTimeoutMs?: number }
): Promise<OperationV2> {
  const signal = opts?.signal;
  const aborted = () => new DOMException('Operation poll aborted', 'AbortError');
  for (;;) {
    if (signal?.aborted) throw aborted();
    const op = await getOperationV2(id, { signal, timeoutMs: opts?.requestTimeoutMs });
    onProgress?.(op);
    if (isSettled(op.status)) return op;
    await new Promise<void>((resolve, reject) => {
      const t = setTimeout(() => {
        signal?.removeEventListener('abort', onAbort);
        resolve();
      }, intervalMs);
      const onAbort = () => {
        clearTimeout(t);
        reject(aborted());
      };
      signal?.addEventListener('abort', onAbort, { once: true });
    });
  }
}

// clearMetadataNoMatch clears a book's MetadataReviewStatus back to null
// so it re-surfaces in the Review dialog. Inverse of markNoMatch.
export async function clearMetadataNoMatch(bookId: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/clear-no-match`, {
    method: 'POST',
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to clear no-match status');
}

/** A label on one metadata candidate, kept as scorer training data. */
export type CandidateFeedbackLabel = 'negative' | 'positive';

export interface CandidateFeedbackInput {
  book_id: string;
  label: CandidateFeedbackLabel;
  /** The search that produced the list; browse = a "Search again" search. */
  query: { title: string; author: string; browse: boolean };
  candidate: MetadataCandidate;
  /** 1-based position by score in the list shown. */
  rank?: number;
  result_count?: number;
}

/**
 * Records "not the best match" (negative) or "the one applied" (positive) for
 * one candidate. Upserts: the same book + query + candidate is one record.
 * Returns the record id, used to undo.
 */
export async function recordCandidateFeedback(
  input: CandidateFeedbackInput
): Promise<{ id: string; label: CandidateFeedbackLabel }> {
  const response = await apiFetch(`${API_BASE}/metadata/candidate-feedback`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to record candidate feedback');
  return unwrapData(await response.json());
}

/** Undoes a label; only removes the record while it still carries `label`. */
export async function deleteCandidateFeedback(
  id: string,
  label: CandidateFeedbackLabel
): Promise<{ removed: boolean }> {
  const response = await apiFetch(
    `${API_BASE}/metadata/candidate-feedback/${encodeURIComponent(id)}?label=${label}`,
    { method: 'DELETE' }
  );
  if (!response.ok) throw await buildApiError(response, 'Failed to remove candidate feedback');
  return unwrapData(await response.json());
}

export async function revertToSnapshot(
  bookId: string,
  timestamp: string
): Promise<{ message: string; book: Book }> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/revert-metadata`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ timestamp }),
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to revert to version');
  return unwrapData(await response.json());
}

export interface BookVersionEntry {
  book_id: string;
  timestamp: string;
  data: string;
}

export async function getBookCOWVersions(
  bookId: string,
  limit?: number
): Promise<BookVersionEntry[]> {
  const params = limit ? `?limit=${limit}` : '';
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/cow-versions${params}`);
  if (!response.ok) throw await buildApiError(response, 'Failed to fetch book versions');
  const data = unwrapData<{ versions?: BookVersionEntry[] }>(await response.json());
  return data.versions || [];
}

export async function pruneBookVersions(
  bookId: string,
  keepCount: number
): Promise<{ pruned: number }> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/cow-versions/prune`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ keep_count: keepCount }),
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to prune versions');
  return unwrapData(await response.json());
}

// Metadata Field States (provenance)
export interface MetadataFieldStateEntry {
  fetched_value?: unknown;
  override_value?: unknown;
  override_locked: boolean;
  /** "repair:<operation id>" when a Repairs apply set the lock; absent for your own lock. */
  lock_source?: string;
  updated_at: string;
}

export type MetadataFieldStates = Record<string, MetadataFieldStateEntry>;

export async function getAudiobookFieldStates(bookId: string): Promise<MetadataFieldStates> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/field-states`);
  if (!response.ok) throw await buildApiError(response, 'Failed to fetch field states');
  const body = await response.json();
  return body.data?.field_states || {};
}

// Open Library Data Dumps
export interface OLDumpTypeStatus {
  filename?: string;
  date?: string;
  download_progress: number;
  import_progress: number;
  record_count: number;
  last_updated?: string;
}

export interface OLDownloadProgress {
  dump_type: string;
  status: 'idle' | 'downloading' | 'complete' | 'error';
  downloaded: number;
  total_size: number;
  error?: string;
  source?: string;
}

export interface OLUploadedFile {
  filename: string;
  size: number;
  mod_time: string;
}

export interface OLDumpStatus {
  enabled: boolean;
  status?: {
    editions: OLDumpTypeStatus;
    authors: OLDumpTypeStatus;
    works: OLDumpTypeStatus;
  };
  downloads?: Record<string, OLDownloadProgress>;
  uploaded_files?: Record<string, OLUploadedFile>;
}

export async function getOLDumpStatus(): Promise<OLDumpStatus> {
  const response = await apiFetch(`${API_BASE}/openlibrary/status`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to get OL dump status');
  }
  // The handler answers inside the {data: …} envelope (since 2026-05-01).
  // Returning the raw body left status, uploaded_files and downloads one level
  // down, so the panel showed every dump as "No data" over a full store.
  const body = await response.json();
  return body?.data ?? body;
}

export async function startOLDumpDownload(
  types?: string[]
): Promise<{ message: string; types: string[]; operation_id?: string }> {
  return wrapTrigger('openlibrary.download', async () => {
    const response = await apiFetch(`${API_BASE}/openlibrary/download`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ types: types || ['editions', 'authors', 'works'] }),
    });
    if (!response.ok) {
      throw await buildApiError(response, 'Failed to start OL dump download');
    }
    const body = await response.json();
    return body?.data ?? body;
  });
}

export async function startOLDumpImport(
  types?: string[]
): Promise<{ message: string; types: string[]; operation_id?: string }> {
  return wrapTrigger('openlibrary.import', async () => {
    const response = await apiFetch(`${API_BASE}/openlibrary/import`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ types: types || ['editions', 'authors', 'works'] }),
    });
    if (!response.ok) throw await buildApiError(response, 'Failed to start OL dump import');
    const body = await response.json();
    return body?.data ?? body;
  });
}

export async function uploadOLDump(
  dumpType: string,
  file: File,
  onProgress?: (percent: number) => void
): Promise<{ message: string; type: string; size: number }> {
  const formData = new FormData();
  formData.append('type', dumpType);
  formData.append('file', file);

  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open('POST', `${API_BASE}/openlibrary/upload`);

    const progressHandler = onProgress
      ? (e: ProgressEvent) => {
          if (e.lengthComputable) {
            onProgress(Math.round((e.loaded / e.total) * 100));
          }
        }
      : null;

    if (progressHandler) {
      xhr.upload.addEventListener('progress', progressHandler);
    }

    xhr.onload = () => {
      if (progressHandler) {
        xhr.upload.removeEventListener('progress', progressHandler);
      }
      if (xhr.status >= 200 && xhr.status < 300) {
        const body = JSON.parse(xhr.responseText);
        resolve(body?.data ?? body);
      } else {
        let msg = 'Failed to upload dump file';
        try {
          const body = JSON.parse(xhr.responseText);
          if (body.error) msg = body.error;
        } catch {
          /* ignore */
        }
        reject(new Error(msg));
      }
    };

    xhr.onerror = () => {
      if (progressHandler) {
        xhr.upload.removeEventListener('progress', progressHandler);
      }
      reject(new Error('Upload network error'));
    };
    xhr.send(formData);
  });
}

export async function deleteOLDumpData(): Promise<{ message: string }> {
  const response = await apiFetch(`${API_BASE}/openlibrary/data`, {
    method: 'DELETE',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to delete OL dump data');
  }
  const body = await response.json();
  return body?.data ?? body;
}

export async function splitCompositeAuthor(
  authorId: number,
  names?: string[]
): Promise<{ authors: { id: number; name: string }[]; books_updated: number }> {
  const response = await apiFetch(`${API_BASE}/authors/${authorId}/split`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(names ? { names } : {}),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to split author');
  }
  const body = await response.json();
  return body.data;
}

export async function renameAuthor(
  authorId: number,
  name: string
): Promise<{ id: number; name: string }> {
  const response = await apiFetch(`${API_BASE}/authors/${authorId}/name`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to rename author');
  }
  const body = await response.json();
  return body.data;
}

/**
 * Queues entities.author-reclassify for the author (POST answers 202 with the
 * operation). Follow the returned id with pollOperationV2: the credits move, and
 * the author is deleted, in that op, which journals them so an undo can restore
 * the author.
 */
export async function reclassifyAuthorAsNarrator(authorId: number): Promise<Operation> {
  const response = await apiFetch(`${API_BASE}/authors/${authorId}/reclassify-as-narrator`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to reclassify author as narrator');
  }
  const body = await response.json();
  return body.data;
}

// --- Task schedules (core's task routes) ---

/**
 * One schedulable kind as the Maintenance tab lists it, built from core's
 * GET /api/core/v1/tasks/schedules and the recent runs of each kind. `name` is
 * the kind. HEAD's per-task "run on startup" flag has no core counterpart (a
 * kind's on-start schedule is declared in code), so it is not listed.
 */
export interface TaskInfo {
  /** The kind ("books.library.scan"). */
  name: string;
  description: string;
  category: 'library' | 'sync' | 'maintenance';
  enabled: boolean;
  /** The schedule's `every` in whole minutes; 0 when the kind has no interval. */
  interval_minutes: number;
  /** "HH:MM" in core.tasks.timezone; set for a kind that runs at a fixed time each day. */
  daily_at?: string;
  run_in_maintenance_window: boolean;
  /** 1-100: the window starts the higher one first. */
  window_priority: number;
  /** Which of an enabled task's starts another setting holds closed right now; absent when none. */
  held?: 'all' | 'timer' | 'window';
  /** RFC 3339: when the newest finished run in the last week ended. */
  last_run?: string;
  is_running: boolean;
  /** Set when config pins the schedule: who or what holds it, and the controls are read-only. */
  locked_by?: string;
}

/** The nightly window's name in a ScheduleConfig.window (core.window.nightly). */
export const NIGHTLY_WINDOW = 'nightly';
/** The priority of a window job that states none (tasks.DefaultWindowPriority). */
export const DEFAULT_WINDOW_PRIORITY = 50;
/** The kind the nightly maintenance window runs as. */
export const NIGHTLY_WINDOW_KIND = 'core.window.nightly';

/** A Go duration string ("24h0m0s", "90m", "1h30m") in whole minutes; 0 when absent or unreadable. */
export function goDurationMinutes(d: string | undefined): number {
  if (!d) return 0;
  const re = /(\d+(?:\.\d+)?)(h|ms|m|s|us|µs|ns)/g;
  let total = 0;
  let matched = '';
  for (let m = re.exec(d); m; m = re.exec(d)) {
    matched += m[0];
    const n = Number(m[1]);
    const unit = m[2];
    total += unit === 'h' ? n * 60 : unit === 'm' ? n : unit === 's' ? n / 60 : 0;
  }
  return matched === d ? Math.round(total) : 0;
}

function categoryOfKind(kind: string): TaskInfo['category'] {
  if (kind.startsWith('books.library.')) return 'library';
  if (/^books\.(deluge|abs|audible)\./.test(kind)) return 'sync';
  return 'maintenance';
}

/**
 * What another setting holds closed on an enabled schedule. The stored schedule
 * says "enabled" even while, say, Settings > Maintenance has the task's nightly
 * switch off, so the list has to ask. A start the schedule doesn't have
 * (no timer, not in the window) isn't "held".
 */
function heldStarts(s: coreTasks.TaskScheduleWire): TaskInfo['held'] {
  if (!s.schedule.enabled) return undefined;
  const hasTimer = Boolean(s.schedule.every || s.schedule.daily_at || s.schedule.cron);
  const hasWindow = Boolean(s.schedule.window);
  const timerHeld = hasTimer && s.timer_open === false;
  const windowHeld = hasWindow && s.window_open === false;
  if (!timerHeld && !windowHeld) return undefined;
  if ((timerHeld || !hasTimer) && (windowHeld || !hasWindow)) return 'all';
  return timerHeld ? 'timer' : 'window';
}

const LAST_RUN_LOOKBACK_MS = 7 * 24 * 60 * 60 * 1000;

export async function getRegisteredTasks(): Promise<TaskInfo[]> {
  const [schedules, runs] = await Promise.all([
    coreTasks.listSchedules(),
    coreTasks.getTimeline({
      from: new Date(Date.now() - LAST_RUN_LOOKBACK_MS).toISOString(),
      limit: OPERATION_TIMELINE_LIMIT,
    }),
  ]);
  const lastRun = new Map<string, string>();
  const running = new Set<string>();
  for (const r of runs) {
    if (r.finished) {
      const prev = lastRun.get(r.kind);
      if (!prev || Date.parse(r.finished) > Date.parse(prev)) lastRun.set(r.kind, r.finished);
    } else if (r.state === 'running' || r.state === 'stopping' || r.state === 'queued') {
      running.add(r.kind);
    }
  }
  return schedules
    .filter((s) => s.kind !== NIGHTLY_WINDOW_KIND)
    .map((s) => ({
      name: s.kind,
      description: s.title || s.kind,
      category: categoryOfKind(s.kind),
      enabled: s.schedule.enabled,
      interval_minutes: goDurationMinutes(s.schedule.every),
      daily_at: s.schedule.daily_at || undefined,
      run_in_maintenance_window: s.schedule.window === NIGHTLY_WINDOW,
      window_priority: s.schedule.priority || DEFAULT_WINDOW_PRIORITY,
      held: heldStarts(s),
      last_run: lastRun.get(s.kind),
      is_running: running.has(s.kind),
      locked_by: s.locked_by || undefined,
    }));
}

/** Starts a run of the kind now (POST /api/core/v1/tasks/definitions/{kind}/runs). */
export async function runTask(
  name: string
): Promise<{ id: string; type: string; message: string }> {
  const started = await coreTasks.startKind(name, {}, 'Failed to run task');
  return {
    id: started.id,
    type: coreTasks.defIdForRun(name),
    message: started.existing ? 'already queued' : started.debounced ? 'held' : 'started',
  };
}

/** Changes a kind's schedule (PATCH /api/core/v1/tasks/schedules/{kind}); only the fields given change. */
export async function updateTaskConfig(
  name: string,
  updates: {
    enabled?: boolean;
    interval_minutes?: number;
    run_in_maintenance_window?: boolean;
    window_priority?: number;
  }
): Promise<void> {
  const patch: Record<string, unknown> = {};
  if (updates.enabled !== undefined) patch.enabled = updates.enabled;
  if (updates.interval_minutes !== undefined) patch.every = `${updates.interval_minutes}m`;
  if (updates.run_in_maintenance_window !== undefined) {
    patch.window = updates.run_in_maintenance_window ? NIGHTLY_WINDOW : null;
  }
  if (updates.window_priority !== undefined) patch.priority = updates.window_priority;
  await coreTasks.updateSchedule(name, patch);
}

export interface RunMaintenanceWindowResult {
  message: string;
  /** True when a maintenance run was already queued, so none was started. */
  folded: boolean;
  /** The new run's id, or the queued run's id when folded. */
  runId: string;
}

/** Starts the nightly window's kind now (core.window.nightly), outside its hours. */
export async function runMaintenanceWindow(): Promise<RunMaintenanceWindowResult> {
  const started = await coreTasks.startKind(
    NIGHTLY_WINDOW_KIND,
    {},
    'Failed to run maintenance window'
  );
  return {
    message: started.existing ? 'Maintenance is already queued' : 'Maintenance window triggered',
    folded: started.existing,
    runId: started.id,
  };
}

export interface MaintenanceWindowStatus {
  enabled: boolean;
  window_start: number;
  window_end: number;
  /** RFC 3339 end of the last finished window run, or '' for none in the last week. */
  last_run_date: string;
  next_run_estimate: string;
  currently_running: boolean;
}

export interface MaintenanceWindowConfig {
  enabled: boolean;
  window_start: number;
  window_end: number;
}

/** The next local time at startHour:00, RFC 3339 (the server's calculateNextWindowRun, in the browser's zone). */
export function nextWindowRun(startHour: number, now = new Date()): string {
  const next = new Date(now);
  next.setHours(startHour, 0, 0, 0);
  if (next <= now) next.setDate(next.getDate() + 1);
  return next.toISOString();
}

/**
 * The window's settings (GET /api/v1/config, `maintenance`) and its runs
 * (core.window.nightly on core's task routes). HEAD's GET
 * /maintenance-window/status is deleted by the tasks flip.
 */
export async function getMaintenanceWindowStatus(): Promise<MaintenanceWindowStatus> {
  const [cfg, page] = await Promise.all([
    getConfig(),
    coreTasks.listRuns({ kinds: [NIGHTLY_WINDOW_KIND], limit: 20 }),
  ]);
  const m = cfg.maintenance;
  const start = m?.window_start ?? 0;
  const live = page.runs.some(
    (r) => !r.finished && (r.state === 'running' || r.state === 'stopping' || r.state === 'queued')
  );
  const last = page.runs
    .map((r) => r.finished)
    .filter((f): f is string => !!f)
    .sort()
    .at(-1);
  return {
    enabled: m?.enabled ?? false,
    window_start: start,
    window_end: m?.window_end ?? 0,
    last_run_date: last ?? '',
    next_run_estimate: nextWindowRun(start),
    currently_running: live,
  };
}

export async function updateMaintenanceWindowConfig(cfg: MaintenanceWindowConfig): Promise<void> {
  const response = await apiFetch(`${API_BASE}/maintenance-window/config`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(cfg),
  });
  if (!response.ok)
    throw await buildApiError(response, 'Failed to update maintenance window config');
}

export interface EnqueuedOperation {
  operation_id: string;
  status: string;
}

// result_data is whatever the operation stored: parsed JSON when it is valid,
// otherwise the raw string the op wrote. null while the run has not finished.
export async function getOperationResult(id: string): Promise<{ result_data: unknown }> {
  const response = await apiFetch(`${API_BASE}/operations/${id}/result`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to get operation result');
  }
  const body = await response.json();
  return body.data;
}

// --- Restore to before a run ---
//
// A run that failed badly keeps a restore point and offers to put the database
// back to it (`restore_offer` in its stored result). Both routes need an
// interactive owner/admin session: an API key is refused (401/403).

/** The offer a run's stored result carries (generated from the Go result struct). */
export type RestoreOffer = NonNullable<RepairApplyResult['restore_offer']>;

/** One other run the restore would also undo. */
export interface RestorePreviewRun {
  id: string;
  kind: string;
  started_at: string;
}

/** GET /restore-offers/:id (not enveloped; internal/server/operation_restore.go restorePreview). */
export interface RestorePreview {
  point: string;
  taken_at: string;
  other_runs: RestorePreviewRun[];
  /** Files have moved since the point: they are put back first. */
  has_file_changes: boolean;
  files_to_move: number;
  /** Later copies whose original is untouched: they stay on disk. */
  copies_left: number;
  /** Files the point's records name that are nowhere to be found. */
  files_missing: number;
  /** The first of those, by path. */
  missing_paths: string[];
}

/**
 * POST /operations/:id/restore answers 202 once the restore is staged and the
 * restart begun, or with `pending` while its run is still putting files back.
 */
export interface RestoreStarted {
  point: string;
  restarting: boolean;
  pending?: boolean;
  run_id?: string;
}

/** The 409 body of a restore whose run did not finish: nothing restarted. */
export interface RestoreRunFailure {
  error: string;
  /** The job that was writing to the library, when one was. */
  blocked: string;
  run_id: string;
}

export async function getRestorePreview(runId: string): Promise<RestorePreview> {
  const response = await apiFetch(`${API_BASE}/restore-offers/${encodeURIComponent(runId)}`);
  if (!response.ok) throw await buildApiError(response, 'Failed to load the restore preview');
  return unwrapData<RestorePreview>(await response.json());
}

/** `confirm` must equal the run id; the server refuses anything else. */
export async function restoreToBeforeRun(runId: string): Promise<RestoreStarted> {
  const response = await apiFetch(`${API_BASE}/operations/${encodeURIComponent(runId)}/restore`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ confirm: runId }),
  });
  if (!response.ok) throw await buildApiError(response, 'The restore failed');
  return unwrapData<RestoreStarted>(await response.json());
}

// --- AI Scan Pipeline Types ---

export interface AIScan {
  id: number;
  status:
    | 'pending'
    | 'scanning'
    | 'enriching'
    | 'cross_validating'
    | 'complete'
    | 'failed'
    | 'canceled'
    // An unreviewed nightly ai-dedup-batch scan replaced by a newer run.
    | 'superseded';
  // The scan that replaced this one, when status is 'superseded'.
  superseded_by?: number;
  mode: 'batch' | 'realtime';
  models: { groups: string; full: string };
  author_count: number;
  created_at: string;
  completed_at?: string;
}

export interface AIScanPhase {
  scan_id: number;
  phase_type: string;
  status: string;
  batch_id?: string;
  model: string;
  started_at?: string;
  completed_at?: string;
}

export interface AIScanResult {
  id: number;
  scan_id: number;
  agreement: 'agreed' | 'groups_only' | 'full_only' | 'disagreed';
  suggestion: {
    action: string;
    canonical_name: string;
    reason: string;
    confidence: string;
    author_ids?: number[];
    /**
     * The author a merge keeps; the other author_ids are folded into it. Absent
     * when none could be chosen, and on rows that are not merges.
     */
    keep_id?: number;
    roles?: SuggestionRoles;
    source: string;
  };
  applied: boolean;
  applied_at?: string;
  /**
   * The other half of a disagreement: the two phases' answers are two rows, and
   * this is the id of the one that is not this. Absent on every other row.
   */
  paired_with?: number;
}

/** What POST /ai/scans/:id/apply answers: the ai.author-scan-apply operation it queued. */
export interface AIScanApplyStarted {
  /** The v2 operation id; follow it with pollOperationV2. */
  id: string;
  type: string;
  status: string;
  scan_id: number;
  results: number;
}

export interface AIScanDetail extends AIScan {
  phases: AIScanPhase[];
}

// --- AI Scan Pipeline API Functions ---

/** Start, apply and cancel only queue or stop work, so one that has not answered by now is lost, not slow. */
export const AI_SCAN_WRITE_TIMEOUT_MS = 60_000;

export async function startAIScan(mode: 'batch' | 'realtime'): Promise<AIScan> {
  const response = await apiFetch(`${API_BASE}/ai/scans`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ mode }),
    timeoutMs: AI_SCAN_WRITE_TIMEOUT_MS,
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to start AI scan');
  }
  const body = await response.json();
  return body.data;
}

export async function listAIScans(): Promise<AIScan[]> {
  const response = await apiFetch(`${API_BASE}/ai/scans`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to list AI scans');
  }
  const body = await response.json();
  const data = body.data;
  return data.scans || [];
}

export async function getAIScan(id: number): Promise<AIScanDetail> {
  const response = await apiFetch(`${API_BASE}/ai/scans/${id}`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to get AI scan');
  }
  const body = await response.json();
  const data = body.data;
  return { ...data.scan, phases: data.phases || [] };
}

export async function getAIScanResults(id: number, agreement?: string): Promise<AIScanResult[]> {
  const params = agreement ? `?agreement=${agreement}` : '';
  const response = await apiFetch(`${API_BASE}/ai/scans/${id}/results${params}`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to get scan results');
  }
  const body = await response.json();
  const data = body.data;
  return data.results || [];
}

/**
 * Merges the authors of the selected merge results. The server validates the
 * request and queues an operation (202); the merges happen in it, and a result is
 * marked applied only once its merge succeeded. Refusals are 409 (superseded or
 * unfinished scan, result already applied) and 400 (not a merge, no keep author).
 */
export async function applyAIScanResults(
  scanID: number,
  resultIDs: number[]
): Promise<AIScanApplyStarted> {
  const response = await apiFetch(`${API_BASE}/ai/scans/${scanID}/apply`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ result_ids: resultIDs }),
    timeoutMs: AI_SCAN_WRITE_TIMEOUT_MS,
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to apply scan results');
  }
  const body = await response.json();
  return body.data;
}

export async function cancelAIScan(id: number): Promise<void> {
  const response = await apiFetch(`${API_BASE}/ai/scans/${id}/cancel`, {
    method: 'POST',
    timeoutMs: AI_SCAN_WRITE_TIMEOUT_MS,
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to cancel scan');
  }
}

// ---- Organize Preview & Execute ----

export interface OrganizePreviewStep {
  action: string;
  description: string;
  from?: string;
  to?: string;
  files?: string[];
  tags?: Record<string, unknown>;
  cover_url?: string;
  warning?: string;
}

export interface OrganizePreviewResponse {
  steps: OrganizePreviewStep[];
  needs_copy: boolean;
  needs_rename: boolean;
  current_path: string;
  target_path: string;
  is_protected: boolean;
  has_book_files: boolean;
  book_file_count: number;
  /** The row the preview describes. Differs from the requested id when that
   *  book is a protected original whose library copy is already organized:
   *  then it is the copy, and the organize changes nothing. */
  book_id?: string;
  /** Set when book_id is a library copy: the protected original asked for. */
  library_copy_of?: string;
}

export interface OrganizeResult {
  message: string;
  book_id: string;
  /** Set when book_id is not the requested book: the copy this organize made,
   *  or the library copy that was already organized. */
  original_book_id?: string;
  old_path: string;
  new_path: string;
  tags_written: number;
  operation_id: string;
}

export async function previewOrganize(bookId: string): Promise<OrganizePreviewResponse> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/preview-organize`);
  if (!response.ok) {
    throw await buildOrganizeError(response, 'Failed to preview organize');
  }
  const body = await response.json();
  return body.data;
}

export async function organizeBook(bookId: string): Promise<OrganizeResult> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/organize`, { method: 'POST' });
  if (!response.ok) {
    throw await buildOrganizeError(response, 'Failed to organize book');
  }
  const body = await response.json();
  return body.data;
}

// ---- Reconciliation ----

export interface ReconcileMatch {
  book_id: string;
  book_title: string;
  old_path: string;
  new_path: string;
  match_type: 'hash' | 'original_hash' | 'filename';
  confidence: 'high' | 'medium' | 'low';
  score: number;
}

export interface ReconcileBrokenRecord {
  book_id: string;
  title: string;
  file_path: string;
  file_hash?: string;
}

export interface ReconcilePreview {
  broken_records: ReconcileBrokenRecord[];
  untracked_files: string[];
  matches: ReconcileMatch[];
  unmatched_books: ReconcileBrokenRecord[];
}

// match_type is the scan's ReconcileMatch.match_type for the item. The server
// keeps the stored hashes only for 'hash'; an item that omits it, or carries
// another type, has them cleared.
export async function startReconcile(
  matches: Array<{
    book_id: string;
    new_path: string;
    match_type?: ReconcileMatch['match_type'];
  }>
): Promise<Operation> {
  return wrapTrigger('reconcile.apply', async () => {
    const response = await apiFetch(`${API_BASE}/operations/reconcile`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ matches }),
    });
    if (!response.ok) throw await buildApiError(response, 'Failed to start reconciliation');
    return unwrapData(await response.json());
  });
}

export async function startReconcileScan(): Promise<Operation> {
  return wrapTrigger('reconcile.scan', async () => {
    const response = await apiFetch(`${API_BASE}/operations/reconcile/scan`, {
      method: 'POST',
    });
    if (!response.ok) throw await buildApiError(response, 'Failed to start reconcile scan');
    const responseData = await response.json();
    const raw = responseData.data ?? responseData;
    return { ...raw, id: raw.id ?? raw.op_id ?? '' } as Operation;
  });
}

export interface LatestReconcileScan {
  /** The newest scan that completed with a readable result: the one `preview` came from. */
  operation: Operation | null;
  preview: ReconcilePreview | null;
  /**
   * The newest run, when it is NOT the scan above: still running or queued,
   * canceled, failed, interrupted, or completed with an unreadable result. null
   * when the newest run is the scan being shown.
   */
  latest_attempt?: Operation | null;
}

export async function getLatestReconcileScan(): Promise<LatestReconcileScan> {
  const response = await apiFetch(`${API_BASE}/operations/reconcile/scan/latest`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to get latest reconcile scan');
  }
  return unwrapData(await response.json());
}

// Diagnostics
export interface DiagnosticsSuggestion {
  id: string;
  action: 'merge_versions' | 'delete_orphan' | 'fix_metadata' | 'reassign_series';
  book_ids: string[];
  primary_id?: string;
  reason: string;
  fix?: Record<string, unknown>;
  applied: boolean;
}

export interface DiagnosticsAIResults {
  status: string;
  schema_version?: number;
  suggestions: DiagnosticsSuggestion[];
  raw_responses: unknown[];
}

/**
 * Starts a diagnostics bundle of the category's sections on core
 * (POST /api/core/v1/diagnostics, core.diagnostics.export). The returned
 * operation_id is the run's id: poll it with getOperationStatus and fetch the
 * zip with downloadDiagnosticsExport. Core's start takes no description.
 */
export async function startDiagnosticsExport(
  category: string
): Promise<{ operation_id: string; status: string }> {
  return wrapTrigger('diagnostics.export', async () => ({
    operation_id: await coreTasks.startDiagnostics(category),
    status: 'queued',
  }));
}

/** The bundle's zip (GET /api/core/v1/diagnostics/{run}). */
export async function downloadDiagnosticsExport(operationId: string): Promise<Blob> {
  return coreTasks.downloadDiagnostics(operationId);
}

/**
 * Starts the AI diagnostics analysis and returns the operation to poll.
 *
 * The declared shape used to include `batch_id` and `request_count`, neither of
 * which the server has ever sent here: both are only known once the run has
 * built its JSONL and created the batch, which happens well after the 202. The
 * caller rendered `request_count` into a toast that therefore always read
 * "undefined request(s)". Both now reach the UI through the operation's own
 * progress message instead.
 */
export async function submitDiagnosticsAI(
  category: string,
  description: string
): Promise<EnqueuedOperation> {
  const response = await apiFetch(`${API_BASE}/diagnostics/submit-ai`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ category, description }),
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to submit AI analysis');
  const body = await response.json();
  return body.data;
}

export async function getDiagnosticsAIResults(operationId: string): Promise<DiagnosticsAIResults> {
  const response = await apiFetch(`${API_BASE}/diagnostics/ai-results/${operationId}`);
  if (!response.ok) throw await buildApiError(response, 'Failed to get AI results');
  const body = await response.json();
  return body.data;
}

export async function applyDiagnosticsSuggestions(
  operationId: string,
  approvedIds: string[]
): Promise<{ applied: number; failed: number; errors: string[] }> {
  const response = await apiFetch(`${API_BASE}/diagnostics/apply-suggestions`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ operation_id: operationId, approved_suggestion_ids: approvedIds }),
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to apply suggestions');
  const body = await response.json();
  return body.data;
}

export interface DBHealthTableStat {
  name: string;
  row_count: number;
}

export interface DBHealthStats {
  sqlite?: {
    tables: DBHealthTableStat[];
    size_bytes: number;
  };
  pebble?: {
    key_count: number;
    size_bytes: number;
    estimated?: boolean;
    error_bound_keys?: number;
  };
  embeddings: {
    vector_count: number;
    size_bytes: number;
    estimated?: boolean;
    error_bound_keys?: number;
  };
  ai_scans: {
    job_count: number;
    pending_count: number;
    size_bytes: number;
    size_source?: string;
  };
  metadata_cache: {
    total_entries: number;
    estimated?: boolean;
    error_bound_keys?: number;
    ttl_days: number;
    /** -1 unless the request passed ?deep=true. */
    expired_entries: number;
    expired_entries_computed?: boolean;
    /** Why a ?deep=true count did not complete. */
    expired_entries_error?: string;
    /** Wall time of the deep walk behind the count (or its failure). */
    expired_entries_elapsed_ms?: number;
    /** 1000-row pages the deep walk read. */
    expired_entries_pages_walked?: number;
  };
  book_path_prefixes?: Array<{ prefix: string; book_count: number }>;
}

/** deep=true also counts expired metadata-cache rows (decodes every row). */
export async function getDBHealthStats(deep = false): Promise<DBHealthStats> {
  const response = await apiFetch(`${API_BASE}/diagnostics/db-health${deep ? '?deep=true' : ''}`);
  if (!response.ok) throw await buildApiError(response, 'Failed to fetch DB health stats');
  const body = await response.json();
  return body.data;
}

// AI Jobs
export interface AIJob {
  id: string;
  type: string;
  batch_id?: string;
  custom_id_prefix: string;
  status: string;
  item_count: number;
  success_count: number;
  error_count: number;
  row_errors?: string;
  error_msg?: string;
  submitted_at?: string;
  completed_at?: string;
  created_at: string;
}

export async function listAIJobs(params?: {
  type?: string;
  status?: string;
  limit?: number;
  offset?: number;
}): Promise<AIJob[]> {
  const qs = new URLSearchParams();
  if (params?.type) qs.set('type', params.type);
  if (params?.status) qs.set('status', params.status);
  if (params?.limit) qs.set('limit', String(params.limit));
  if (params?.offset) qs.set('offset', String(params.offset));
  const url = qs.toString() ? `${API_BASE}/ai-jobs?${qs}` : `${API_BASE}/ai-jobs`;
  const response = await apiFetch(url);
  if (!response.ok) throw await buildApiError(response, 'Failed to fetch AI jobs');
  const body = await response.json();
  return body.data?.jobs ?? [];
}

// --- User tag API functions ---

// DetailedBookTag carries the source attribution alongside the
// tag string. `source='user'` is a human-applied label; everything
// else (`system`, potentially future sources) is server-applied
// provenance and should be rendered as non-deletable in the UI.
export interface DetailedBookTag {
  tag: string;
  source: string;
  created_at: string;
}

// getBookTagsDetailed returns tags with their source attribution
// so the frontend can render user-applied and system-applied
// tags differently. System tags follow the namespace from
// migrations 47/48 — dedup:*, metadata:source:*, metadata:language:*,
// etc. — and are the result of automatic server-side actions.
export async function getBookTagsDetailed(bookId: string): Promise<DetailedBookTag[]> {
  const response = await apiFetch(`${API_BASE}/audiobooks/${bookId}/tags-detailed`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to get detailed tags');
  }
  const data = unwrapData<{ tags?: DetailedBookTag[] }>(await response.json());
  return data.tags ?? [];
}

export async function bulkUpdateTags(
  bookIds: string[],
  addTags: string[],
  removeTags: string[]
): Promise<number> {
  const response = await apiFetch(`${API_BASE}/audiobooks/batch-tags`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      book_ids: bookIds,
      add_tags: addTags,
      remove_tags: removeTags,
    }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to bulk update tags');
  }
  const data = unwrapData<{ updated: number }>(await response.json());
  return data.updated;
}

export async function listAllUserTags(): Promise<Array<{ tag: string; count: number }>> {
  const response = await apiFetch(`${API_BASE}/tags`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to list tags');
  }
  const data = await response.json();
  return data.data?.tags ?? data.tags ?? [];
}

// --- Column config preferences ---

export interface ColumnConfig {
  visibleColumns: string[]; // column IDs
  columnOrder: string[]; // column IDs in display order
  columnWidths: Record<string, number>; // column ID -> width in px
}

const COLUMN_CONFIG_KEY = 'library_column_config';

export async function getUserColumnConfig(): Promise<ColumnConfig | null> {
  const response = await apiFetch(`${API_BASE}/preferences/${COLUMN_CONFIG_KEY}`);
  if (!response.ok) return null;
  const data = unwrapData<{ value?: string }>(await response.json());
  if (!data.value) return null;
  try {
    return JSON.parse(data.value) as ColumnConfig;
  } catch {
    return null;
  }
}

export async function saveUserColumnConfig(config: ColumnConfig): Promise<void> {
  const response = await apiFetch(`${API_BASE}/preferences/${COLUMN_CONFIG_KEY}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ value: JSON.stringify(config) }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to save column config');
  }
}

export async function deleteUserColumnConfig(): Promise<void> {
  const response = await apiFetch(`${API_BASE}/preferences/${COLUMN_CONFIG_KEY}`, {
    method: 'DELETE',
  });
  // Ignore 404 — config may not exist
  if (!response.ok && response.status !== 404) {
    throw await buildApiError(response, 'Failed to delete column config');
  }
}

// --- Saved filter presets (USER-QUICK-FILTERS) ---

export interface SavedFilterPreset {
  id: string;
  name: string;
  filters: FilterOptions;
  selectedTags?: string[];
}

const FILTER_PRESETS_KEY = 'library_filter_presets';

export async function getSavedFilterPresets(): Promise<SavedFilterPreset[]> {
  const response = await apiFetch(`${API_BASE}/preferences/${FILTER_PRESETS_KEY}`);
  if (!response.ok) return [];
  const data = unwrapData<{ value?: string }>(await response.json());
  if (!data.value) return [];
  try {
    const parsed = JSON.parse(data.value);
    return Array.isArray(parsed) ? (parsed as SavedFilterPreset[]) : [];
  } catch {
    return [];
  }
}

export async function saveSavedFilterPresets(presets: SavedFilterPreset[]): Promise<void> {
  const response = await apiFetch(`${API_BASE}/preferences/${FILTER_PRESETS_KEY}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ value: JSON.stringify(presets) }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to save filter presets');
  }
}

// --- Embedding-based deduplication ---

// T016: unified scoring band values (match internal/dedup/unified/score.go constants).
export type DedupBand = 'CERTAIN' | 'HIGH' | 'MEDIUM' | 'REVIEW';

// T016: single evidence signal stored in ScoreBreakdown.
//
// These field names are the JSON tags on unified.Signal in
// internal/dedup/unified/score.go -- NOT a restatement of them. Until 2026-09-01
// this interface declared `value`, `weight` and `primary`, none of which the Go
// side has ever emitted, so every field but `kind` and `evidence` arrived
// `undefined` and the evidence panel rendered blank in production. There is no
// custom MarshalJSON; the struct tags are the whole contract.
//
// NOTE there is deliberately no `primary` here: the backend does not serialize
// the primary/supporting classification. See `isPrimaryKind` in
// components/review/evidence/signalLabels.ts for how the frontend re-derives it
// and why that is a stopgap.
export interface DedupSignal {
  kind: string; // e.g. "exact_file", "embedding_high", "duration"
  raw: number; // unscaled measurement (cosine 0.961, Hamming 0.93, ...)
  confidence: number; // calibrated P(duplicate | this signal), 0–1; ComposeScore reads THIS
  evidence: string; // human-readable description for UI
  fp_version?: string; // fingerprint-algorithm version; omitted for non-acoustic signals
  rule?: string; // exact-layer rule name on an `exact_rule` provenance signal (file_hash, title_author, ...)
}

// T016: composite score breakdown stored on each candidate.
export interface DedupScoreBreakdown {
  score: number; // 0–100 composite
  band: string; // CERTAIN | HIGH | MEDIUM | REVIEW
  signals: DedupSignal[];
  skipped_reason?: string;
  formula: string; // scoring algorithm version tag
}

export interface DedupCandidate {
  id: number;
  entity_type: 'book' | 'author';
  entity_a_id: string;
  entity_b_id: string;
  // 'manual' = a pair a human enqueued via POST /dedup/candidates.
  layer: 'exact' | 'embedding' | 'llm' | 'manual';
  similarity?: number;
  llm_verdict?: string;
  llm_reason?: string;
  status: 'pending' | 'merged' | 'dismissed';
  created_at: string;
  updated_at: string;
  // T016 extensions
  band?: DedupBand;
  formula_version?: string;
  score?: number;
  score_breakdown?: DedupScoreBreakdown;
  // 'manual' when a human enqueued or pinned the pair for review; such rows
  // are exempt from automated purge / auto-merge passes. source_note is the
  // reason they gave.
  source?: string;
  source_note?: string;
  // The LLM review's verdict on a pinned (source 'manual') row, kept as
  // advice for the human reviewer. It never changes the row's status, band
  // or score and never merges or dismisses. Empty on every other row.
  ai_advice_verdict?: string;
  ai_advice_reason?: string;
  ai_advice_at?: string;
  // Inline book enrichment, populated only when getDedupCandidates is called
  // with include_books=true. Lets the unified UI render rich cards
  // (title/author/path/metadata-quality) without per-book getBook() fetches.
  // null when the entity is a non-book type or the lookup missed.
  book_a?: Book | null;
  book_b?: Book | null;
  // Which book to keep and why, decided on the server by the version rule (an
  // m4b with chapters beats an m4b without, which beats other formats;
  // metadata decides between copies of the same kind). Sent with
  // include_books=true. Absent when a book's files could not be read.
  keep?: DedupKeepChoice;
}

/** One side of a pair as the keep choice saw it. */
export interface DedupKeepSideFacts {
  /** 'm4b_with_chapters' | 'm4b_without_chapters' | 'other_format' | 'none' */
  content: string;
  chapters: number;
  /** 'table' | 'unknown' | 'n/a' */
  chapter_source: string;
  files: number;
  in_library: boolean;
  not_in_library?: string;
  /** The side in words, e.g. "one m4b with 24 chapters". */
  summary: string;
}

/** The server's pick for a pair (keep_choice.go). */
export interface DedupKeepChoice {
  keep_id?: string;
  side?: 'a' | 'b';
  /** The better copy is outside the library: the reviewer picks. */
  held?: boolean;
  /** Held because the files say these are not two copies of one book. */
  different_books?: boolean;
  /** The reason, as a sentence. */
  why: string;
  a: DedupKeepSideFacts;
  b: DedupKeepSideFacts;
}

export interface DedupCandidatesResponse {
  candidates: DedupCandidate[];
  total: number;
}

export interface DedupStats {
  entity_type: string;
  layer: string;
  status: string;
  count: number;
}

/**
 * URL of the duplicate-candidate export (GET /dedup/candidates/export) for the
 * given filters. Pure: builds a string and performs no request, so the caller
 * can hand it to an anchor click and let the browser save the file. Empty
 * filters are omitted.
 */
export function dedupCandidatesExportUrl(
  filters: {
    layer?: string | null;
    band?: string | null;
    status?: string | null;
    q?: string | null;
    entity_id?: string | null;
    entity_type?: string | null;
    both_unmatched?: boolean;
  },
  format: 'csv' | 'json'
): string {
  const qs = new URLSearchParams({ format });
  if (filters.status) qs.set('status', filters.status);
  if (filters.layer) qs.set('layer', filters.layer);
  if (filters.band) qs.set('band', filters.band);
  if (filters.q?.trim()) qs.set('q', filters.q.trim());
  if (filters.entity_id) qs.set('entity_id', filters.entity_id);
  if (filters.entity_type) qs.set('entity_type', filters.entity_type);
  if (filters.both_unmatched) qs.set('both_unmatched', 'true');
  return `${API_BASE}/dedup/candidates/export?${qs}`;
}

export async function getDedupCandidates(
  params?: {
    entity_type?: string;
    status?: string;
    layer?: string;
    min_similarity?: number;
    limit?: number;
    offset?: number;
    // T016 extensions
    band?: string;
    include_breakdown?: boolean;
    // When true, each candidate row carries inline book_a/book_b objects.
    include_books?: boolean;
    // When true, only pairs where NEITHER book has matched metadata are returned
    // (both low-quality, need manual matching).
    both_unmatched?: boolean;
    // Restrict to candidates where EITHER side of the pair is this entity --
    // the "this book's duplicates" view behind the ?book= deep link. Filtered
    // server-side at scan level, so `total` covers the whole matching set and
    // the result can be paginated like any other filter.
    entity_id?: string;
    // Only pairs whose BOTH books belong to this series (the rule the series
    // summary counts by). Scan level, so `total` covers the whole series.
    series_id?: number;
    // Free-text search, applied server-side at scan level so `total` counts
    // every match rather than the ones that fit on the page. Matches the
    // candidate's own layer/band/entity IDs, plus the title, author and file
    // path of the books on either side.
    q?: string;
  },
  opts?: { signal?: AbortSignal }
): Promise<DedupCandidatesResponse> {
  const qs = new URLSearchParams();
  if (params?.entity_type) qs.set('entity_type', params.entity_type);
  if (params?.status) qs.set('status', params.status);
  if (params?.layer) qs.set('layer', params.layer);
  if (params?.min_similarity != null) qs.set('min_similarity', String(params.min_similarity));
  if (params?.band) qs.set('band', params.band);
  if (params?.include_breakdown) qs.set('include_breakdown', 'true');
  if (params?.include_books) qs.set('include_books', 'true');
  if (params?.both_unmatched) qs.set('both_unmatched', 'true');
  if (params?.q?.trim()) qs.set('q', params.q.trim());
  if (params?.entity_id) qs.set('entity_id', params.entity_id);
  if (params?.series_id != null) qs.set('series_id', String(params.series_id));
  if (params?.limit != null) qs.set('limit', String(params.limit));
  if (params?.offset != null) qs.set('offset', String(params.offset));
  const url = qs.toString() ? `${API_BASE}/dedup/candidates?${qs}` : `${API_BASE}/dedup/candidates`;
  // apiFetch has always accepted a signal; this function simply never plumbed
  // one through, which is why the dedup UI reached past it to a raw fetch.
  const response = await apiFetch(url, {
    signal: opts?.signal,
    timeoutMs: DEDUP_CANDIDATES_TIMEOUT_MS,
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch dedup candidates');
  }
  const responseData = await response.json();
  return responseData.data;
}

export async function getDedupStats(): Promise<{ stats: DedupStats[] }> {
  const response = await apiFetch(`${API_BASE}/dedup/stats`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch dedup stats');
  }
  const responseData = await response.json();
  return responseData.data;
}

// linkDedupCandidate links the candidate's two books into a version group.
// Renamed from mergeDedupCandidate (naming-audit class "merge vs link
// verbs", docs/audits/2026-09-25-interface-naming-consistency.md class 2).
export async function linkDedupCandidate(
  id: number,
  keepId?: string
): Promise<MergeJobStart | null> {
  // When keepId is provided, the backend uses it as the link primary
  // (which book is kept). When omitted, the backend falls back to
  // auto-select by format/bitrate/size. keepId must match the candidate's
  // entity_a_id or entity_b_id, otherwise the server returns 400.
  const init: RequestInit = { method: 'POST' };
  if (keepId) {
    init.headers = { 'Content-Type': 'application/json' };
    init.body = JSON.stringify({ keep_id: keepId });
  }
  const response = await apiFetch(`${API_BASE}/dedup/candidates/${id}/link`, init);
  // 409 = candidate was already linked/stale — the backend already marked it
  // merged and fired the event. Treat as success so the UI drops the row.
  if (response.status === 409) return null;
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to link dedup candidate');
  }
  return mergeJobStartOf(response);
}

/**
 * What a merge route answers once the merge runs as a books.dedup.candidate-merge
 * run: 202 with the run id. Follow it with awaitMergeJob.
 */
export interface MergeJobStart {
  operation_id: string;
  scope: string;
}

/** The merge run's Result (deduphandler.MergeJobResult). */
export interface MergeJobResult {
  scope: string;
  requested: number;
  merged: number;
  already_merged: number;
  refused: number;
  failed: number;
  failures?: Array<{ candidate_id?: number; reason: string }>;
  merged_away_book_ids?: string[];
  candidates_updated?: number;
  caches_cleared: boolean;
  verify: {
    checked: number;
    gone: number;
    still_live?: string[];
    stale_pairs_closed: number;
    error?: string;
  };
}

/** A merge run's end: its status, its error and its Result when it stored one. */
export interface MergeJobEnd {
  operationId: string;
  status: string;
  errorMessage?: string | null;
  result: MergeJobResult | null;
}

/** The run id of a 202 merge answer, or null for an in-request (200) answer. */
async function mergeJobStartOf(response: Response): Promise<MergeJobStart | null> {
  if (response.status !== 202) return null;
  const body = await response.json();
  const data = body?.data ?? body;
  const id = data?.operation_id ?? data?.id;
  return typeof id === 'string' && id !== '' ? { operation_id: id, scope: data.scope ?? '' } : null;
}

/** Follows a merge run to its end and reads its Result. */
export async function awaitMergeJob(
  operationId: string,
  onProgress?: (op: OperationV2) => void,
  opts?: { signal?: AbortSignal }
): Promise<MergeJobEnd> {
  const done = await pollOperationV2(operationId, onProgress, 1000, { signal: opts?.signal });
  let result: MergeJobResult | null = null;
  try {
    const { result_data } = await getOperationResult(operationId);
    if (result_data && typeof result_data === 'object') result = result_data as MergeJobResult;
  } catch (e) {
    console.warn('Could not read the merge run result', e);
  }
  return { operationId, status: done.status, errorMessage: done.error_message, result };
}

/**
 * Merge the listed pairs (the lane's "Merge selected") in ONE run, one pair
 * after another server-side.
 */
export async function linkDedupCandidates(ids: number[]): Promise<MergeJobStart | MergeJobResult> {
  const response = await apiFetch(`${API_BASE}/dedup/candidates/link-selected`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ candidate_ids: ids }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to merge the selected pairs');
  }
  const start = await mergeJobStartOf(response.clone());
  if (start) return start;
  const body = await response.json();
  return body.data as MergeJobResult;
}

// rejectDedupCandidate marks a candidate pair as not-duplicates. Renamed
// from dismissDedupCandidate (naming-audit class "dismiss vs reject vs
// undo", docs/audits/2026-09-25-interface-naming-consistency.md class 3).
export async function rejectDedupCandidate(id: number): Promise<void> {
  const response = await apiFetch(`${API_BASE}/dedup/candidates/${id}/reject`, {
    method: 'POST',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to reject dedup candidate');
  }
}

export interface BulkMergeDedupResult {
  attempted: number;
  merged: number;
  failed: number;
  failures?: Array<{ candidate_id: number; reason: string }>;
}

/**
 * Merge every candidate matching a filter. Destructive and irreversible.
 *
 * The filter fields here must stay in parity with getDedupCandidates. Any
 * filter a reviewer can apply to the list but cannot send here silently widens
 * the merge beyond the set they are looking at -- which is what `band` did
 * before it was added on both sides. `both_unmatched` is deliberately absent:
 * it is not a candidate-level filter (the signal lives on the Book), so the
 * endpoint cannot express it and callers must refuse the bulk action while it
 * is active rather than send a wider filter than the reviewer sees.
 */
// bulkLinkDedupCandidates was renamed from bulkMergeDedupCandidates
// (naming-audit class "merge vs link verbs",
// docs/audits/2026-09-25-interface-naming-consistency.md class 2): every
// matching candidate's books are linked into a version group, not merged
// into one file.
// `q` (in BulkDedupCandidateFilter) is the list endpoint's free-text search.
// Omitting it here would merge every candidate matching the OTHER filters --
// the whole pending queue, where the reviewer was looking at a handful of
// search hits. Exactly the failure `band` caused before it was added on both
// sides.
export async function bulkLinkDedupCandidates(
  filter: BulkDedupCandidateFilter
): Promise<BulkMergeDedupResult | MergeJobStart> {
  const response = await apiFetch(`${API_BASE}/dedup/candidates/bulk-link`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(filter),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to bulk-link dedup candidates');
  }
  const start = await mergeJobStartOf(response.clone());
  if (start) return start;
  const responseData = await response.json();
  return responseData.data;
}

/**
 * The filter both bulk endpoints accept. Kept as ONE type so bulk-link and
 * bulk-reject cannot drift: the server binds both bodies with the same code
 * (bindBulkCandidateFilter), and a field one side sends and the other drops
 * widens that action past what the reviewer selected.
 */
export interface BulkDedupCandidateFilter {
  entity_type?: string;
  status?: string;
  layer?: string;
  min_similarity?: number;
  max_similarity?: number;
  band?: string;
  entity_id?: string;
  q?: string;
  /**
   * How many candidates the reviewer confirmed. The server answers 409
   * FILTER_CHANGED (see filterChangedOf) and writes nothing when the filter
   * now matches a different count.
   */
  expected_total?: number;
  /** bulk-link only: keep every pair's A or B side. Empty lets the merge elect. */
  keep_side?: 'a' | 'b';
  /**
   * Pairs the reviewer skipped for now. Only narrows: they are left out of the
   * count, the merge and the dismiss alike.
   */
  exclude_ids?: number[];
}

export interface BulkRejectDedupResult {
  attempted: number;
  rejected: number;
  failed: number;
  failures?: Array<{ candidate_id: number; reason: string }>;
  /** The ids actually dismissed; pass them to revertBulkRejectDedupCandidates to undo. */
  rejected_ids?: number[];
}

export interface RevertBulkRejectResult {
  attempted: number;
  reverted: number;
  failed: number;
  failures?: Array<{ candidate_id: number; reason: string }>;
  reverted_ids?: number[];
}

/**
 * When `err` is a bulk endpoint's 409 FILTER_CHANGED, how many candidates the
 * filter matches now; otherwise null.
 */
export function filterChangedOf(err: unknown): { expected: number; matched: number } | null {
  if (!(err instanceof ApiError) || err.status !== 409) return null;
  const d = err.data as { code?: string; expected_total?: number; matched?: number } | undefined;
  if (d?.code !== 'FILTER_CHANGED' || typeof d.matched !== 'number') return null;
  return { expected: d.expected_total ?? 0, matched: d.matched };
}

/**
 * How many candidates a filter-scoped bulk action would act on, counted by
 * the server with the same function bulk-link / bulk-reject re-evaluate (dead
 * rows and non-book pairs excluded). Show this in the confirmation and send it
 * back as expected_total; the list's `total` is a paging hint, not this count.
 */
export async function countBulkDedupCandidates(
  filter: BulkDedupCandidateFilter,
  opts?: { signal?: AbortSignal }
): Promise<number> {
  const response = await apiFetch(`${API_BASE}/dedup/candidates/bulk-count`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(filter),
    signal: opts?.signal,
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to count matching candidates');
  }
  const responseData = await response.json();
  return responseData.data.matched;
}

/** Undo a bulk dismiss by id: dismissed -> pending, guarded per row. */
export async function revertBulkRejectDedupCandidates(
  candidateIds: number[]
): Promise<RevertBulkRejectResult> {
  const response = await apiFetch(`${API_BASE}/dedup/candidates/bulk-reject/revert`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ candidate_ids: candidateIds }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to revert the bulk dismiss');
  }
  const responseData = await response.json();
  return responseData.data;
}

/**
 * Reject every PENDING candidate matching a filter -- the backend for
 * "Select all N matching" + Dismiss in the review UI. The server re-evaluates
 * the filter, refuses manual (hand-pinned) rows and rows whose status changed
 * since, and is capped at bulk_apply_max_items like bulk-link.
 */
export async function bulkRejectDedupCandidates(
  filter: BulkDedupCandidateFilter
): Promise<BulkRejectDedupResult> {
  const response = await apiFetch(`${API_BASE}/dedup/candidates/bulk-reject`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(filter),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to bulk-reject dedup candidates');
  }
  const responseData = await response.json();
  return responseData.data;
}

export interface ClusterMergeResult {
  status: string;
  merged_books: number;
  candidates_updated: number;
  // Pairs the books were linked for but whose status could not be written
  // (they still read pending), and why no pair could be marked at all.
  failed_candidate_ids?: number[];
  candidates_error?: string;
  result?: unknown;
}

// linkDedupCluster links a set of book IDs into one version group. Renamed
// from mergeDedupCluster (naming-audit class "merge vs link verbs",
// docs/audits/2026-09-25-interface-naming-consistency.md class 2).
// If primaryBookId is provided, that book is forced as the version-group
// primary (overrides the bookIsBetter auto-pick based on path origin,
// curation, format, bitrate, size). If omitted, the backend auto-picks.
export async function linkDedupCluster(
  bookIds: string[],
  primaryBookId?: string
): Promise<ClusterMergeResult | MergeJobStart> {
  const body: Record<string, unknown> = { book_ids: bookIds };
  if (primaryBookId) {
    body.primary_book_id = primaryBookId;
  }
  const response = await apiFetch(`${API_BASE}/dedup/candidates/link-cluster`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to link dedup cluster');
  }
  const start = await mergeJobStartOf(response.clone());
  if (start) return start;
  const responseData = await response.json();
  return responseData.data;
}

export interface DedupSeriesSummary {
  series_id: number;
  series_name: string;
  cluster_count: number;
  book_count: number;
  candidate_count: number;
}

export async function listDedupCandidateSeries(opts?: {
  signal?: AbortSignal;
}): Promise<DedupSeriesSummary[]> {
  const response = await apiFetch(`${API_BASE}/dedup/candidates/series-summary`, {
    signal: opts?.signal,
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to list dedup series summary');
  }
  const envelope = await response.json();
  return envelope.data.series || [];
}

export interface SeriesMergeResult {
  series_id: number;
  clusters_merged: number;
  books_merged: number;
  candidates_updated: number;
  failures?: string[];
}

// linkDedupCandidateSeries was renamed from mergeDedupCandidateSeries
// (naming-audit class "merge vs link verbs",
// docs/audits/2026-09-25-interface-naming-consistency.md class 2).
export async function linkDedupCandidateSeries(seriesId: number): Promise<SeriesMergeResult> {
  const response = await apiFetch(`${API_BASE}/dedup/candidates/link-series`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ series_id: seriesId }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to link dedup series');
  }
  const responseData = await response.json();
  return responseData.data;
}

// rejectDedupCluster was renamed from dismissDedupCluster (naming-audit
// class "dismiss vs reject vs undo",
// docs/audits/2026-09-25-interface-naming-consistency.md class 3).
//
// With candidateIds the server dismisses exactly those pairs (each must still be
// pending and lie within bookIds, or it is reported in skipped_candidate_ids);
// without, it dismisses every pending pair among bookIds, including ones a
// reviewer's filter hides.
export async function rejectDedupCluster(
  bookIds: string[],
  candidateIds?: number[]
): Promise<{
  status: string;
  dismissed: number;
  failed_candidate_ids?: number[];
  skipped_candidate_ids?: number[];
}> {
  const response = await apiFetch(`${API_BASE}/dedup/candidates/reject-cluster`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(
      candidateIds ? { book_ids: bookIds, candidate_ids: candidateIds } : { book_ids: bookIds }
    ),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to reject dedup cluster');
  }
  const responseData = await response.json();
  return responseData.data;
}

// Remove one or more books from a cluster by dismissing only the
// edges between them and the remaining cluster members. Pairs
// involving a removed book with books OUTSIDE the cluster are left
// alone. Accepts either a single book ID (× button) or a list of
// IDs (multi-select split).
export async function removeFromDedupCluster(
  clusterBookIds: string[],
  removeBookIds: string | string[]
): Promise<{
  status: string;
  dismissed: number;
  removed: number;
  failed_candidate_ids?: number[];
}> {
  const body: Record<string, unknown> = {
    cluster_book_ids: clusterBookIds,
  };
  if (Array.isArray(removeBookIds)) {
    body.remove_book_ids = removeBookIds;
  } else {
    body.remove_book_id = removeBookIds;
  }
  const response = await apiFetch(`${API_BASE}/dedup/candidates/remove-from-cluster`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to remove book from dedup cluster');
  }
  const responseData = await response.json();
  return responseData.data;
}

// What the Clusters view needs to say "N more pairs for these books are on
// other pages": one request for the whole page. other_pairs is the number of
// distinct pairs touching the cluster that match the list's filter and are not
// in page_candidate_ids; per_book is each book's own count (books with none are
// omitted).
export interface DedupBookPairCountsRequest {
  clusters: Array<{ key: string; book_ids: string[] }>;
  page_candidate_ids: number[];
  status?: string;
  layer?: string;
  band?: string;
  q?: string;
  both_unmatched?: boolean;
  // The ?book= deep link: counts only pairs touching this book, like the list.
  entity_id?: string;
}

export interface DedupBookPairCounts {
  key: string;
  other_pairs: number;
  per_book: Array<{ book_id: string; count: number }>;
}

export async function getDedupBookPairCounts(
  req: DedupBookPairCountsRequest,
  opts?: { signal?: AbortSignal }
): Promise<DedupBookPairCounts[]> {
  const response = await apiFetch(`${API_BASE}/dedup/candidates/book-pair-counts`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
    signal: opts?.signal,
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to count pairs on other pages');
  }
  const envelope = await response.json();
  return envelope.data?.clusters ?? [];
}

// --- Split-book backfill (MAYDEPLOY-G2/G3/G4) ---

export interface SplitBookCandidate {
  id: string;
  parent_folder: string;
  book_ids: string[];
  suggested_title: string;
  suggested_author: string;
  sequential_pattern: string;
  shape: 'parent' | 'grandparent' | string;
}

export interface SplitBookCandidatesResponse {
  candidates: SplitBookCandidate[];
  total: number;
}

export interface SplitBookMergeResult {
  keep_id?: string;
  merged_files?: number;
  merged_sources?: number;
  [key: string]: unknown;
}

// Trigger the split-book backfill scan (dedup.split-book-scan op).
// Backend returns {op_id: "..."} — normalized to an Operation-shaped
// object so the caller can drop it into useOperationsStore.startPolling.
export async function triggerSplitBookScan(): Promise<Operation> {
  return wrapTrigger('dedup.split-book-scan', async () => {
    const response = await apiFetch(`${API_BASE}/dedup/split-book-scan`, {
      method: 'POST',
    });
    if (!response.ok) {
      throw await buildApiError(response, 'Failed to trigger split-book scan');
    }
    const responseData = await response.json();
    const raw = (responseData.data ?? {}) as Record<string, unknown>;
    const id = (raw.id ?? raw.op_id ?? '') as string;
    return { ...raw, id, type: (raw.type as string) ?? 'dedup.split-book-scan' } as Operation;
  });
}

// Fetch all persisted split-book candidates. The backend does NOT paginate
// — clusters are small (hundreds at most) — so callers paginate client-side.
export async function getSplitBookCandidates(): Promise<SplitBookCandidatesResponse> {
  const response = await apiFetch(`${API_BASE}/dedup/split-book-candidates`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch split-book candidates');
  }
  const responseData = await response.json();
  return responseData.data;
}

// Merge a single split-book candidate cluster. If keepId is omitted the
// backend uses the suggested keep (BookIDs[0], earliest ULID). On success
// the candidate row is deleted server-side.
export async function mergeSplitBookCandidate(
  id: string,
  keepId?: string
): Promise<SplitBookMergeResult> {
  const init: RequestInit = { method: 'POST' };
  if (keepId) {
    init.headers = { 'Content-Type': 'application/json' };
    init.body = JSON.stringify({ keep_id: keepId });
  }
  const response = await apiFetch(
    `${API_BASE}/dedup/split-book-candidates/${encodeURIComponent(id)}/merge`,
    init
  );
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to merge split-book candidate');
  }
  const responseData = await response.json();
  return responseData.data;
}

// The /dedup/scan, /dedup/scan-llm and /dedup/embed handlers answer
// `{op_id}`, not an Operation row, so `.id` was undefined on all three: the
// optimistic bell entry (wrapTrigger reads `id`) never registered, and any
// caller polling the result asked for GET /operations/v2/undefined. Normalise
// the way triggerDedupAcoustID already did.
function normalizeOpIdResponse(raw: unknown): Operation {
  const body = (raw ?? {}) as Partial<Operation> & { op_id?: string };
  return { ...body, id: body.id ?? body.op_id ?? '' } as Operation;
}

// All trigger* dedup endpoints return the full Operation row (id, type,
// status, progress, ...). Returning the bare Operation lets callers
// register the op with useOperationsStore.startPolling immediately so the
// bell icon and Activity page surface the op without waiting for the next
// 15s background sweep — that wait is what made fast scans look invisible
// after the user clicked "Re-scan" or "Re-embed All".
export async function triggerDedupScan(): Promise<Operation> {
  return wrapTrigger('dedup.full-scan', async () => {
    const response = await apiFetch(`${API_BASE}/dedup/scan`, { method: 'POST' });
    if (!response.ok) throw await buildApiError(response, 'Failed to trigger dedup scan');
    return normalizeOpIdResponse((await response.json()).data);
  });
}

// startDedupRunAll enqueues dedup.run-all: the Review page's one-button
// "Find all duplicates" run, executed server-side as one resumable operation
// (internal/plugins/dedup/run_all.go). Starts books.dedup.run-all on core's task
// routes, which never refuse because a library scan is running.
// The op previews unless told otherwise (owner rule 2026-09-25): dryRun=true
// runs only the read-only score check and lists the steps a live run would
// start; dryRun=false runs every step for real. The mode is always sent.
export async function startDedupRunAll(dryRun: boolean): Promise<Operation> {
  return wrapTrigger('dedup.run-all', async () => {
    const started = await coreTasks.startDef(
      'dedup.run-all',
      { dry_run: dryRun },
      'Failed to start the duplicate check'
    );
    return normalizeOpIdResponse({ id: started.id, type: 'dedup.run-all' });
  });
}

/** Result payload of a finished dedup.run-all (GET /operations/:id/result). */
export interface DedupRunAllResult {
  /** True for a preview, which starts no child op and writes nothing. */
  dry_run?: boolean;
  /** Steps a preview left out because they cannot run without writing. */
  preview_skipped?: { id: string; label: string; def_id: string; reason: string }[] | null;
  steps: { id: string; label: string; child_op_id: string }[];
  skipped: string[] | null;
  rescore_preview: DedupRescoreResult | null;
}

export async function triggerDedupLLM(): Promise<Operation> {
  return wrapTrigger('dedup.llm-review', async () => {
    const response = await apiFetch(`${API_BASE}/dedup/scan-llm`, { method: 'POST' });
    if (!response.ok) throw await buildApiError(response, 'Failed to trigger dedup LLM scan');
    return normalizeOpIdResponse((await response.json()).data);
  });
}

export async function triggerDedupAcoustID(): Promise<Operation> {
  return wrapTrigger('acoustid.scan', async () => {
    const response = await apiFetch(`${API_BASE}/dedup/scan-acoustid`, { method: 'POST' });
    if (!response.ok) throw await buildApiError(response, 'Failed to trigger AcoustID scan');
    const raw = (await response.json()).data ?? {};
    return { ...raw, id: raw.id ?? raw.op_id ?? '' } as Operation;
  });
}

// Starts books.acoustid.lookup-online on core's task routes. Sends every BookFile's whole-file chromaprint to
// acoustid.org's /v2/lookup and stores the top MusicBrainz recording
// match (score ≥ 0.85). Requires the server-side ACOUSTID_API_KEY env
// var; otherwise the op fails fast with a clear message.
export async function triggerAcoustIDOnlineLookup(force = false): Promise<Operation> {
  return wrapTrigger('acoustid.lookup-online', async () => {
    const started = await coreTasks.startDef(
      'acoustid.lookup-online',
      { force },
      'Failed to trigger AcoustID online lookup'
    );
    return { id: started.id, type: 'acoustid.lookup-online' } as Operation;
  });
}

export async function triggerFingerprintBackfill(
  scope: 'missing' | 'all' = 'missing'
): Promise<Operation> {
  return wrapTrigger('acoustid.fingerprint-rescan', async () => {
    const response = await apiFetch(`${API_BASE}/dedup/fingerprint-rescan`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ scope }),
    });
    if (!response.ok) throw await buildApiError(response, 'Failed to trigger fingerprint backfill');
    const raw = (await response.json()).data ?? {};
    return { ...raw, id: raw.id ?? raw.op_id ?? '' } as Operation;
  });
}

export interface AcoustIDSegmentComparison {
  segment: string;
  hash_a: string;
  hash_b: string;
  match: boolean;
}

export interface AcoustIDCompareResponse {
  book_a: Book;
  book_b: Book;
  overall_score: number;
  segment_scores: AcoustIDSegmentComparison[];
}

export async function compareAcoustID(
  bookAID: string,
  bookBID: string,
  opts?: { signal?: AbortSignal }
): Promise<AcoustIDCompareResponse> {
  const response = await apiFetch(
    `${API_BASE}/audiobooks/${encodeURIComponent(bookAID)}/compare-acoustid?other=${encodeURIComponent(bookBID)}`,
    { method: 'POST', signal: opts?.signal }
  );
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to compare AcoustID fingerprints');
  }
  const responseData = await response.json();
  return responseData.data ?? responseData;
}

// Enqueues the dedup.purge-stale UOS op so the cleanup appears in the bell
// just like every other user-triggered backend action. Returns the op id;
// the actual deleted count lands in the op's final progress message which
// the bell reads.
export async function purgeStaleCandidates(): Promise<{ op_id: string }> {
  return wrapTrigger('dedup.purge-stale', async () => {
    const response = await apiFetch(`${API_BASE}/dedup/purge-stale`, { method: 'POST' });
    if (!response.ok) throw await buildApiError(response, 'Failed to purge stale candidates');
    const data = (await response.json()).data ?? {};
    return { op_id: data.op_id ?? '', id: data.op_id ?? '' } as { op_id: string; id: string };
  });
}

export async function triggerEmbedScan(): Promise<Operation> {
  return wrapTrigger('dedup.embed-scan', async () => {
    const response = await apiFetch(`${API_BASE}/dedup/embed`, { method: 'POST' });
    if (!response.ok) throw await buildApiError(response, 'Failed to trigger embedding scan');
    return normalizeOpIdResponse((await response.json()).data);
  });
}

// Enqueues acoustid.reset-all followed by a forced acoustid.fingerprint-rescan.
// Both ops share the "acoustid.fingerprint" concurrency key so the rescan
// queues behind the reset and runs sequentially.
export async function resetAcoustIDFingerprints(): Promise<{
  reset_op_id: string;
  rescan_op_id: string;
}> {
  return wrapTrigger('acoustid.reset-all', async () => {
    const response = await apiFetch(`${API_BASE}/dedup/reset-acoustid`, { method: 'POST' });
    if (!response.ok) throw await buildApiError(response, 'Failed to reset AcoustID fingerprints');
    const data = (await response.json()).data ?? {};
    return {
      reset_op_id: data.reset_op_id ?? data.op_id ?? '',
      rescan_op_id: data.rescan_op_id ?? '',
      op_id: data.reset_op_id ?? data.op_id ?? '',
      id: data.reset_op_id ?? data.op_id ?? '',
    } as { reset_op_id: string; rescan_op_id: string; op_id: string; id: string };
  });
}

// ── API Key management ────────────────────────────────────────────────────────

export type APIKeyKind = 'personal' | 'ai' | 'bootstrap' | 'startup' | 'imported';

export interface APIKey {
  id: string;
  user_id: string;
  name: string;
  scopes: string[];
  status: 'active' | 'inactive' | 'needs_confirmation' | 'expired' | 'revoked';
  /** The sort of key; each has its own prefix (core auth KeyKind). */
  kind?: APIKeyKind;
  /** The server made it by itself; only live ones are listed, under All Keys. */
  automatic?: boolean;
  created_at: string;
  last_used_at?: string;
  last_used_ip?: string;
  use_count: number;
  expires_at?: string;
  deactivated_at?: string;
  revoked_at?: string;
  identifier: string;
  days_since_last_use: number | null;
  never_used: boolean;
  username?: string;
  /** What the owner typed to tell this key from their others; absent when there is none. */
  description?: string;
}

export interface CreateAPIKeyRequest {
  name: string;
  /** Optional: at most 1024 characters, one line (core refuses a control character). */
  description?: string;
  scopes?: string[];
  /** 'ai' for a key an AI app signs in with (mcp_); left out for any other. */
  kind?: 'personal' | 'ai';
  // The expiry: expires_in_days (1 to 1096; 0 is the default) or expires_at
  // (an RFC 3339 instant at most 1096 days out), never both; neither is the
  // 30-day default.
  expires_in_days?: number;
  expires_at?: string;
  user_id?: string;
}

export interface CreateAPIKeyResponse {
  id: string;
  name: string;
  token: string;
  scopes: string[];
  expires_at?: string;
  created_at: string;
  /** Set when the server shortened the requested expiry (e.g. to the calling key's). */
  note?: string;
}

// Every API-key call goes to the books route, under identity as well as before
// it: that route mints a key through the one shared scope rule, so the key holds
// the ambient scopes an audiobook client needs to sync progress. Core's native
// key routes do not add them (F4-08 B10sk); src/services/apiKeysRoute.guard.test.ts
// fails if a call to one comes back.

export async function createAPIKey(body: CreateAPIKeyRequest): Promise<CreateAPIKeyResponse> {
  const response = await apiFetch(`${API_BASE}/auth/api-keys`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to create API key');
  }
  const body_data = await response.json();
  return body_data.data;
}

export async function listAPIKeys(all?: boolean): Promise<APIKey[]> {
  const url = all ? `${API_BASE}/auth/api-keys?all=true` : `${API_BASE}/auth/api-keys`;
  const response = await apiFetch(url);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to list API keys');
  }
  const body_data = await response.json();
  return body_data.data?.api_keys ?? [];
}

export async function getAPIKey(id: string): Promise<APIKey> {
  const response = await apiFetch(`${API_BASE}/auth/api-keys/${id}`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to get API key');
  }
  const body_data = await response.json();
  return body_data.data;
}

export async function updateAPIKeyStatus(
  id: string,
  status: 'active' | 'inactive'
): Promise<APIKey> {
  const response = await apiFetch(`${API_BASE}/auth/api-keys/${id}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ status }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to update API key status');
  }
  const body_data = await response.json();
  return body_data.data;
}

export async function revokeAPIKey(id: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/auth/api-keys/${id}`, {
    method: 'DELETE',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to revoke API key');
  }
}

const KEY_BLOCK_PREFIX = 'core.auth.apikey.block.';

/** Which kinds of key the server refuses. Rejects for a caller who may not read core's settings. */
export async function getBlockedKeyKinds(): Promise<Record<APIKeyKind, boolean>> {
  const response = await apiFetch('/api/core/v1/settings');
  if (!response.ok) throw await buildApiError(response, 'Failed to read the key switches');
  const settings = (await response.json()) as Record<string, { effective?: unknown }>;
  const on = (kind: APIKeyKind) => {
    const state = settings[KEY_BLOCK_PREFIX + kind];
    if (!state) throw new Error('This server has no key switches');
    return state.effective === true;
  };
  return {
    personal: on('personal'),
    ai: on('ai'),
    bootstrap: on('bootstrap'),
    startup: on('startup'),
    imported: on('imported'),
  };
}

export async function setKeyKindBlocked(kind: APIKeyKind, blocked: boolean): Promise<void> {
  const response = await apiFetch('/api/core/v1/settings', {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ set: { [KEY_BLOCK_PREFIX + kind]: blocked } }),
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to change the key switch');
}

// Cache stats types and functions
export interface CacheStatsDuration {
  count: number;
  sum: number;
}

// Go nil maps serialize as JSON null; use Record | null to match the server shape.
export type CacheMisses = Record<string, number> | null;
export type CacheInvalidations = Record<string, number> | null;
export type CacheEvictions = Record<string, number> | null;

export interface CacheStatsEntry {
  name: string;
  hits: number;
  misses: CacheMisses;
  sets: number;
  invalidations: CacheInvalidations;
  evictions: CacheEvictions;
  size: number;
  hit_rate?: number; // null when no misses
  get_duration_seconds: CacheStatsDuration;
}

export interface CacheStatsResponse {
  caches: CacheStatsEntry[];
  generated_at: string;
}

export async function getCacheStats(): Promise<CacheStatsResponse> {
  const response = await apiFetch(`${API_BASE}/cache/stats`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch cache stats');
  }
  const body_data = await response.json();
  return body_data.data ?? body_data;
}

// ─── Chapter Consolidation (MATCH-2) ─────────────────────────────────────────
//
// The synchronous GET /maintenance/chapter-groups and POST
// /maintenance/merge-chapter-groups routes were deleted on 2026-05-01
// (ASYNC-CLEAN-1), which left the Maintenance card answering "endpoint not
// found". Both are now maintenance jobs (scan-chapter-groups,
// merge-chapter-groups) started through POST /maintenance/jobs/:job_id; the
// structured result is read from GET /operations/:id/result once the run ends.

/** One reviewed group a real merge applies (from a merge preview). */
export interface ChapterGroupSelection {
  primary_book_id: string;
  book_ids: string[];
  fingerprint: string;
  /** Per-group acknowledgement for a LOW-confidence group; the server refuses low without it. */
  allow_low_confidence?: boolean;
}

export interface ChapterGroupsParams {
  min_files?: number;
  max_per_file_duration?: number;
  path_prefix?: string;
  /** Required for a real merge: exactly the previewed groups to apply. */
  groups?: ChapterGroupSelection[];
}

export interface ChapterMemberSnapshot {
  book_id: string;
  title: string;
  file_count: number;
  duration: number;
  updated_at: string;
  /** "id|path" of each file, sorted; part of the group fingerprint. */
  files?: string[];
}

/** Per-group outcome. The merge-only fields are absent on a scan. */
export interface ChapterGroup {
  primary_book_id: string;
  book_ids: string[];
  source_book_ids: string[];
  common_title: string;
  total_duration: number;
  file_count: number;
  directory: string;
  /** Each member's position, parallel to book_ids ("7", or "2-05" for disc 2 track 5). */
  index_labels?: string[];
  /** Positions missing from the run ("7", "40..45"). */
  gaps?: string[];
  /** M from "N of M" track titles, when present. */
  declared_total?: number;
  /** Members with a known duration; durations are advisory, never required. */
  durations_known?: number;
  confidence?: 'high' | 'medium' | 'low';
  /** Why the detector grouped these records (and any missing evidence). */
  reasons?: string[];
  /** Per-member review detail, parallel to book_ids. */
  member_titles?: string[];
  member_files?: string[];
  /** Seconds; 0 = unknown. */
  member_durations?: number[];
  members?: ChapterMemberSnapshot[];
  /** What the preview saw; a real merge sends it back and drifted groups are skipped. */
  fingerprint?: string;
  /** would_merge / would_skip / blocked (dry run) or merged / partial / failed / drifted / blocked. */
  status?:
    | 'would_merge'
    | 'would_skip'
    | 'blocked'
    | 'drifted'
    | 'selection_mismatch'
    | 'merged'
    | 'partial'
    | 'failed';
  /** Why the group is never merged: a detection blocker (non-primary versions, protected files,
   * duplicate or sparse positions) or data a merge cannot carry. */
  blockers?: string[];
  /** Fields copied from the sources onto the primary's EMPTY fields (asin, narrator, series, author). */
  metadata_fills?: string[];
  primary_title?: string;
  /** set = filename-derived title replaced; kept = curated title left alone. */
  title_action?: 'set' | 'kept' | 'kept_locked';
  books_merged?: number;
  files_moved?: number;
  /** Combine journal id; the merge is reversed by undoing this journal. */
  journal_id?: string;
  errors?: string[];
}

/** Structured result both chapter jobs persist on their operation. */
export interface ChapterGroupsResult {
  job: 'scan-chapter-groups' | 'merge-chapter-groups';
  dry_run: boolean;
  params: ChapterGroupsParams & { dry_run: boolean };
  groups_found: number;
  total_books_affected: number;
  groups_skipped_duplicate_copies?: number;
  /** Numbered runs rejected as not chapters (bare years, a few scattered positions). */
  groups_skipped_not_sequence?: number;
  /** Position-titled records whose path is a folder (already multi-file). */
  books_skipped_not_single_file?: number;
  books_excluded?: number;
  books_merged: number;
  books_skipped: number;
  groups_failed: number;
  groups_blocked?: number;
  groups_drifted?: number;
  /** Selections that were not exactly one detected group of their folder (refused; preview again). */
  groups_selection_mismatch?: number;
  groups: ChapterGroup[];
}

// ─── SHA Duplicate File Detection (FILE-SHA-2) ───────────────────────────────

export interface DuplicateFileInfo {
  book_file_id: string;
  book_id: string;
  book_title: string;
  file_path: string;
  book_path: string;
  file_size_bytes: number;
}

export interface DuplicateFileGroup {
  hash: string;
  file_count: number;
  book_count: number;
  total_size_bytes: number;
  files: DuplicateFileInfo[];
}

export interface DuplicateFilesResult {
  groups: DuplicateFileGroup[];
  total_wasted_bytes: number;
  total_groups: number;
}

/**
 * Runs a read-only maintenance job to its end and returns the result it stored.
 * The scans read the whole library, so they are jobs and not one long request.
 */
async function runScanJob<T>(jobId: string): Promise<T> {
  const { operation_id: opId } = await runMaintenanceJob(jobId);
  if (!opId) throw new Error('The server did not return an operation id');
  const op = await pollOperation(opId);
  if (op.status !== 'completed') {
    throw new Error(op.error_message || `Operation ${opId} ended ${op.status}`);
  }
  const { result_data } = await getOperationResult(opId);
  if (!result_data || typeof result_data !== 'object') {
    throw new Error(`Operation ${opId} finished without a result`);
  }
  return result_data as T;
}

/** The largest groups first; `total_groups` counts the ones the list leaves out. */
export function scanDuplicateFiles(): Promise<DuplicateFilesResult> {
  return runScanJob<DuplicateFilesResult>('scan-duplicate-files');
}

// ── MATCH-4: metadata-hash duplicate scan ─────────────────────────────────────

export interface MetadataHashDupBook {
  id: string;
  title: string;
  file_count: number;
}

export interface MetadataHashDupGroup {
  hash: string;
  book_count: number;
  /** At most 20 of them. */
  books: MetadataHashDupBook[];
}

export interface MetadataHashDuplicatesResult {
  groups: MetadataHashDupGroup[];
  total_duplicate_books: number;
  total_groups: number;
}

export function findMetadataHashDuplicates(): Promise<MetadataHashDuplicatesResult> {
  return runScanJob<MetadataHashDuplicatesResult>('scan-metadata-hash-dups');
}

// ── Hash coverage stats + backfill ────────────────────────────────────────────

export interface BookFileHashStatsByLib {
  path: string;
  total_files: number;
  with_hash: number;
  missing_hash: number;
}

export interface BookFileHashStats {
  total_book_files: number;
  with_file_hash: number;
  missing_file_hash: number;
  with_original_hash: number;
  total_books: number;
  books_with_no_files: number;
  by_library: BookFileHashStatsByLib[];
}

export async function getBookFileHashStats(): Promise<BookFileHashStats> {
  const response = await apiFetch(`${API_BASE}/maintenance/book-file-hash-stats`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch hash stats');
  }
  const body = await response.json();
  return body.data ?? body;
}

export interface BackfillHashesResult {
  dry_run: boolean;
  updated: number;
  skipped: number;
  failed: number;
}

export async function backfillFileHashes(dryRun = false): Promise<{ operation_id: string }> {
  const response = await apiFetch(
    `${API_BASE}/maintenance/jobs/${encodeURIComponent('backfill-file-hashes')}`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ dry_run: dryRun }),
    }
  );
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to start backfill file hashes job');
  }
  return unwrapData(await response.json());
}

// New: metadata hash stats + backfill
export interface BookMetadataHashStats {
  total_books: number;
  with_metadata_hash: number;
  missing_metadata_hash: number;
  with_asin_or_isbn: number;
  missing_hash_has_id: number;
  by_library: BookMetadataHashStatsByLib[];
}

export interface BookMetadataHashStatsByLib {
  path: string;
  total_books: number;
  with_metadata_hash: number;
  missing_metadata_hash: number;
  missing_hash_has_id: number;
}

export async function getBookMetadataHashStats(): Promise<BookMetadataHashStats> {
  const response = await apiFetch(`${API_BASE}/maintenance/book-metadata-hash-stats`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch metadata hash stats');
  }
  const body = await response.json();
  return body.data ?? body;
}

export interface AcoustIDStats {
  total_files: number;
  with_fingerprint: number;
  by_library: { library_root: string; total_files: number; with_fingerprint: number }[];
}

export async function getAcoustIDStats(): Promise<AcoustIDStats> {
  const response = await apiFetch(`${API_BASE}/maintenance/acoustid-stats`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch AcoustID stats');
  }
  const body = await response.json();
  return body.data?.data ?? body.data ?? body;
}

export async function backfillMetadataHashes(dryRun = false): Promise<{ operation_id: string }> {
  const response = await apiFetch(
    `${API_BASE}/maintenance/jobs/${encodeURIComponent('backfill-metadata-source-hash')}`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ dry_run: dryRun }),
    }
  );
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to start backfill metadata job');
  }
  return unwrapData(await response.json());
}

// ── Unified Maintenance Jobs ──────────────────────────────────────────────────

export interface MaintenanceJobDef {
  id: string;
  name?: string;
  description: string;
  category?: string;
  can_resume: boolean;
  /** The job's DefaultParams(); dry_run here is what an omitted dry_run means. */
  default_params?: Record<string, unknown> | null;
  permission?: string;
}

export interface MaintenanceJobsResult {
  jobs: MaintenanceJobDef[];
}

export async function listMaintenanceJobs(): Promise<MaintenanceJobDef[]> {
  const response = await apiFetch(`${API_BASE}/maintenance/jobs`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to list maintenance jobs');
  }
  const body = unwrapData<MaintenanceJobsResult>(await response.json());
  return body.jobs ?? [];
}

/** One member of a grouped fix operation (internal/fixgroups). */
export interface FixGroupMember {
  /** The registered task kind the group starts. */
  kind: string;
  /** A report: it finds problems and changes no book. */
  check_only?: boolean;
  /** Why a default Fix run leaves it out; it runs only when ticked. */
  fix_off?: string;
  /** Why a group run can never start it (it needs input). */
  needs_input?: string;
  /** Why it must not run at all for now. */
  held?: string;
}

/** A grouped fix operation: kind books.fix.<id>, preview = Check, live = Fix. */
export interface FixGroup {
  id: string;
  kind: string;
  title: string;
  summary: string;
  members: FixGroupMember[];
}

/** One member's line in a finished group run (FixGroupResult in fix_groups.go). */
export interface FixMemberResult {
  kind: string;
  run_id?: string;
  state: 'succeeded' | 'planned' | 'failed' | 'canceled' | 'no_preview' | 'not_started' | string;
  error?: string;
}

export interface FixGroupResult {
  group: string;
  mode: 'check' | 'fix' | string;
  members: FixMemberResult[];
}

/** GET /maintenance/fix-groups: the grouped fix operations, members in run order. */
export async function listFixGroups(): Promise<FixGroup[]> {
  const response = await apiFetch(`${API_BASE}/maintenance/fix-groups`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to list the fix groups');
  }
  const body = unwrapData<{ groups?: FixGroup[] }>(await response.json());
  return body.groups ?? [];
}

// params carries a job's custom keys (e.g. min_files); dry_run always comes
// from the dryRun argument so a stray params.dry_run cannot override it.
//
// An omitted dryRun OMITS the key, and the server then applies the job's
// advertised default -- a dry run for every job that advertises one. This used
// to default to false, so every caller that did not choose (the Manual Fixes
// "Run" button among them) asked for a real mutation.
export async function runMaintenanceJob(
  jobId: string,
  dryRun?: boolean,
  params: Record<string, unknown> = {}
): Promise<{ operation_id: string }> {
  const payload: Record<string, unknown> = { ...params };
  delete payload.dry_run;
  if (dryRun !== undefined) payload.dry_run = dryRun;
  const response = await apiFetch(`${API_BASE}/maintenance/jobs/${encodeURIComponent(jobId)}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
  });
  if (!response.ok) {
    throw await buildApiError(response, `Failed to run maintenance job "${jobId}"`);
  }
  // The dispatcher answers 202 {data: {operation_id}}. This returned the
  // envelope itself, so every caller read operation_id as undefined.
  const body = await response.json();
  return body.data ?? body;
}

export async function startOptimize(): Promise<{ operation_id: string }> {
  return wrapTrigger('maintenance.library-optimize', async () => {
    const { id } = await triggerOp(
      'maintenance.library-optimize',
      {},
      'Failed to start optimize operation'
    );
    return { operation_id: id };
  });
}

// ── Metadata provider throttle holds ──────────────────────────────────────────

/** One active provider hold, as GET /metadata/providers/throttles serves it. */
export interface ProviderThrottle {
  provider_id: string;
  reason: string;
  detail?: string;
  until: string;
  set_at?: string;
  /** Server-computed, so the UI never does clock arithmetic against `until`. */
  seconds_remaining: number;
}

/** Lists the metadata providers currently held (quota, auth or rate-limit). */
export async function getProviderThrottles(): Promise<ProviderThrottle[]> {
  const response = await apiFetch(`${API_BASE}/metadata/providers/throttles`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to load provider throttles');
  }
  const body = await response.json();
  const payload = body?.data ?? body;
  return (payload?.throttles as ProviderThrottle[] | undefined) ?? [];
}

/**
 * Releases one metadata provider's active hold early:
 * DELETE /api/core/v1/integrations/metadata/instances/{id}/hold (F7-09). 204
 * whether a hold was released or none was active; a 409 hold_changed means a
 * new hold replaced the one read, and the caller re-reads the list.
 */
export async function releaseProviderHold(provider: string): Promise<void> {
  await releaseIntegrationHold('metadata', provider);
}

// QuickQuery matches the QuickQuery interface defined in web/src/types/index.ts.
export interface QuickQueryItem {
  id: string;
  label: string;
  count: number;
  filter: Record<string, unknown>;
}

/** Fetches the six preset quick-filter counts for the Library header kebab menu. */
export async function getQuickQueries(): Promise<QuickQueryItem[]> {
  const response = await apiFetch(`${API_BASE}/library/quick-queries`);
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to load quick queries');
  }
  const data = unwrapData<{ queries?: QuickQueryItem[] }>(await response.json());
  return data.queries ?? [];
}

// --- T016: Unified Dedup API extensions ---

// BookDetail returned by the breakdown endpoint (book + files).
export interface DedupBookDetail {
  id: string;
  title: string;
  author_id?: string | null;
  author_name?: string;
  series_id?: number | null;
  series_name?: string;
  narrator?: string;
  format?: string;
  duration?: number;
  file_size?: number;
  file_path?: string;
  cover_url?: string;
  files: Array<{
    id: string;
    file_path: string;
    format?: string;
    bitrate?: number;
    file_size?: number;
    duration?: number;
  }>;
  // Canonical runtime (database.BookRuntime): the sum over the book's files,
  // with how many of them carried a duration.
  runtime?: BookRuntime;
}

// BookRuntime mirrors database.BookRuntime. `seconds` is the full runtime only
// when every counted file had a duration (or source is book_aggregate); for a
// partial runtime it is a lower bound.
export interface BookRuntime {
  seconds: number;
  source: 'files' | 'book_aggregate' | 'none';
  files_counted: number;
  files_known: number;
  all_files_missing?: boolean;
  // Missing rows with no present copy: chapters not on disk. They count with
  // their durations; only an unknown duration makes the runtime partial.
  files_missing_unmatched?: number;
  book_aggregate_sec?: number;
}

// Response shape for GET /api/v1/dedup/candidates/:id/breakdown.
export interface DedupCandidateBreakdownResponse {
  candidate: DedupCandidate;
  book_a: DedupBookDetail | null;
  book_b: DedupBookDetail | null;
}

// Fetch a single candidate with full score breakdown + both books' details.
// Used by CandidateCompareDrawer to render the side-by-side comparison.
export async function getDedupCandidateBreakdown(
  id: number,
  signal?: AbortSignal
): Promise<DedupCandidateBreakdownResponse> {
  const response = await apiFetch(`${API_BASE}/dedup/candidates/${id}/breakdown`, { signal });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch candidate breakdown');
  }
  const responseData = await response.json();
  return responseData.data;
}

// Response shape for POST /api/v1/dedup/rescore.
export interface DedupRescoreResult {
  inspected: number;
  skipped: number;
  changed: number;
  applied: boolean;
  band_deltas: Record<string, number>; // e.g. {"HIGH→CERTAIN": 3}
}

// Re-run unified.ComposeScore over stored signal sets of all pending candidates.
// Pass apply=false for a dry-run (returns counts without persisting).
export async function rescoreDedupCandidates(apply = false): Promise<DedupRescoreResult> {
  const response = await apiFetch(`${API_BASE}/dedup/rescore`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ apply }),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to rescore dedup candidates');
  }
  const responseData = await response.json();
  return responseData.data;
}

// --- Tool lifecycle ---

export interface ToolStatus {
  name: string;
  mode: 'managed' | 'system' | 'custom' | 'disabled';
  available: boolean;
  resolved_path?: string;
  version?: string;
}

export async function getTools(): Promise<ToolStatus[]> {
  const response = await apiFetch(`${API_BASE}/tools`, {
    credentials: 'include',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch tools');
  }
  return unwrapData(await response.json());
}

export async function installTool(name: string): Promise<{ path: string; version: string }> {
  const response = await apiFetch(`${API_BASE}/tools/${name}/install`, {
    method: 'POST',
    credentials: 'include',
  });
  if (!response.ok) {
    throw await buildApiError(response, `Failed to install ${name}`);
  }
  return unwrapData(await response.json());
}

// --- Local AI backend status (GET /ai/backends/status) ---

export interface AIBackendModelStatus {
  name: string;
  pulled: boolean;
}

/** One enabled local OpenAI-compatible ai instance, as the server probed it. */
export interface AIBackendStatus {
  /** The instance, "ai/<id>". */
  ref: string;
  name: string;
  url: string;
  reachable: boolean;
  error?: string;
  embedding_model?: AIBackendModelStatus;
  llm_model?: AIBackendModelStatus;
}

/**
 * Since the F7-09 flip the route reports every enabled local
 * OpenAI-compatible ai instance; HEAD reported one backend chosen by the
 * removed ai_backend modes.
 */
export interface AIBackendsStatus {
  backends: AIBackendStatus[];
}

export async function getAIBackendsStatus(): Promise<AIBackendsStatus> {
  const response = await apiFetch(`${API_BASE}/ai/backends/status`, {
    credentials: 'include',
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch AI backend status');
  }
  const body = await response.json();
  const data = (body?.data ?? body) as Partial<AIBackendsStatus> | undefined;
  return { backends: Array.isArray(data?.backends) ? data.backends : [] };
}

export async function pullAIBackendModel(
  model: string
): Promise<{ model: string; pulled: boolean }> {
  const response = await apiFetch(`${API_BASE}/ai/backends/pull-model`, {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ model }),
  });
  if (!response.ok) {
    throw await buildApiError(response, `Failed to pull model ${model}`);
  }
  const body = await response.json();
  return body.data;
}

// =====================================================================
// Universal Review Queue (PR-A2 frontend for the PR-A1 backend).
//
// Field-name note: the backend serialises ReviewItem with snake_case struct
// tags (dedup_key, folder_ref, created_at, updated_at); the count endpoint's
// by_kind map and the approve endpoint's chosen_action were camelCase gin.H
// literal keys until the 2026-09-25 snake_case naming sweep converted them.
// Types below mirror the wire shapes exactly; do not normalise.
// =====================================================================

/** A single review-queue hold. `payload` is a JSON STRING (opaque here — the
 *  producer op decides its shape); callers JSON.parse it defensively. */
export interface ReviewItem {
  id: string;
  kind: string;
  dedup_key: string;
  folder_ref: string;
  status: string;
  summary: string;
  payload: string;
  created_at: string;
  updated_at: string;
  /** The action a HUMAN chose when approving, which may disagree with the payload's
   *  recommendedAction. Empty while pending, and empty on holds decided before
   *  2026-08-06. A later re-approve prefers it over the recommendation, so this is the
   *  durable record that an override happened. */
  chosen_action?: string;
  /** Set only while status is "applying": the action the apply claim is applying.
   *  Approving the item with no explicit action finishes that claim. */
  apply_claim_action?: string;
  /** True while status is "applying" when the claim is a re-run of an interrupted
   *  apply. A failed re-run leaves the item held (it does not go back to the queue). */
  apply_claim_rerun?: boolean;
  /** Set while status is "needs_attention": the action of the interrupted apply an
   *  operator abandoned (POST /review/items/:id/abandon-apply). It may be half done. */
  apply_abandoned_action?: string;
}

/** One section of the unified review queue, as GET /review/summary counts it. */
export interface ReviewSummarySection {
  id: string;
  /** disabled: switched off or not set up. unavailable: it could not be counted now. */
  state: 'ok' | 'disabled' | 'unavailable';
  actionable: number;
  reason?: { code: string; text: string };
}

export interface ReviewSummary {
  sections: ReviewSummarySection[];
  total_actionable: number;
  generated_at: string;
}

/**
 * What needs the owner, per section of the unified review queue. The server
 * keeps the counts for a minute; `refresh` recounts (after an action).
 */
export async function getReviewSummary(
  opts: { refresh?: boolean; signal?: AbortSignal } = {}
): Promise<ReviewSummary> {
  const response = await apiFetch(
    `${API_BASE}/review/summary${opts.refresh ? '?refresh=true' : ''}`,
    { signal: opts.signal, timeoutMs: REVIEW_ITEMS_TIMEOUT_MS }
  );
  if (!response.ok) throw await buildApiError(response, 'Failed to load the review queue');
  const body = await response.json();
  return body.data;
}

/** GET /review/count → data.{count, by_kind, applying, needs_attention}. count and
 *  by_kind cover PENDING items only; applying counts items held by an apply claim
 *  (running now, applied but not yet recorded, or interrupted), and needs_attention
 *  items whose interrupted apply was abandoned. Neither appears in any pending list. */
export interface ReviewCount {
  count: number;
  by_kind: Record<string, number>;
  applying: number;
  needs_attention: number;
}

/** GET /review/items → flat {items, count, limit, offset, total} (RespondWithList,
 *  no `data` wrapper).
 *
 *  🔴 `total` IS SCOPED TO THE FILTER, not to the queue. The store applies `kind`
 *  BEFORE taking the length (internal/database/review_store.go, ListReviewItems:
 *  `total := len(all)` after the Kind loop), so a kind-filtered request answers
 *  with that kind's pending count and NOT with the queue's. A caller that renders
 *  this as "N pending" beside a kind selector will understate the queue by
 *  whatever the other kinds hold. Use the polled /review/count for the all-kinds
 *  number. */
export interface ReviewItemsPage {
  items: ReviewItem[];
  count: number;
  limit: number;
  offset: number;
  total: number;
}

export interface ReviewItemsFilter {
  status?: string;
  kind?: string;
  /** Only items the classifier suggests this action for. */
  action?: string;
  /**
   * Case-insensitive substring narrowing, sent as `q`.
   *
   * The server applies it BEFORE taking the total, so `total` on the response
   * means "matches" and not "matches within the page you asked for". That is the
   * whole reason it exists: the regroup lane caps its fetch at 500 rows, and on
   * the production queue measured 2026-09-01 the largest single kind held 714
   * pending items, so 214 of them could not be found by typing.
   *
   * The server matches the hold's own columns and the STRING VALUES inside its
   * payload -- not the payload's JSON keys, so `q=folder` is not a match-all.
   */
  search?: string;
  limit?: number;
  offset?: number;
}

/** One item a bulk approve REFUSED to act on. Bulk approve uses each item's own
 *  recommendation, so a hold whose recommendation is undecidable
 *  is skipped and the batch continues. */
export interface ReviewBulkSkip {
  id: string;
  /** The action that was refused — usually "insufficient-evidence". */
  action: string;
  reason: string;
  /** The refusal's stable code (REVIEW_ACTION_NOT_DECIDABLE, REVIEW_ALREADY_APPLIED,
   *  REVIEW_APPLY_IN_PROGRESS, REVIEW_APPLY_INTERRUPTED, REVIEW_APPLY_PARTIAL, ...). A skip
   *  coded as applied, in progress, interrupted or partial (a first run that failed after it
   *  may have written, held applying) is NOT still pending. */
  code?: string;
}

/** One item a bulk action could not complete. In \`failed\` the item keeps the status
 *  it had, so it stays in the list and a resend of its id retries it; in
 *  \`applied_unrecorded\` the apply already ran and it must NOT be resent. */
export interface ReviewBulkFail {
  id: string;
  reason: string;
}

/** One bulk-approved item that applied and carries a note to read. */
export interface ReviewBulkNote {
  id: string;
  /** What a reviewer should check on an item that DID apply: a combine that left a
   *  file unattached, an approve recorded without applying, and so on. */
  note: string;
}

/** POST /review/bulk → data.{action, processed, ...id buckets}. Note: the
 *  backend reports `processed`, NOT an `affected` count.
 *
 *  🔴 `skipped` MUST BE SURFACED. A bulk approve that silently drops items is how a
 *  reviewer believes they cleared a queue they did not. */
export interface ReviewBulkResult {
  action: string;
  approved?: string[];
  applied?: string[];
  rejected?: string[];
  not_found?: string[];
  skipped?: ReviewBulkSkip[];
  /** Items whose apply errored before it completed; the batch carried on past them.
   *  They keep their status, so resending their id retries them. MUST be surfaced. */
  failed?: ReviewBulkFail[];
  /** Items whose apply SUCCEEDED but whose "applied" status write failed. The work is
   *  done and the item is held "applying". Approving it again records the result
   *  without re-running the apply while the server keeps running; after a restart it
   *  re-runs the apply, which skips work already done. MUST be surfaced. */
  applied_unrecorded?: ReviewBulkFail[];
  /** True on an approve while review_apply_enabled is off: approvals were recorded
   *  but nothing was applied. */
  apply_disabled?: boolean;
  /** Items that applied and carry a note to read (a combine warning, for example). Only
   *  items that ended applied are listed. MUST be surfaced: the apply ran, but part of
   *  it may need a person to look. */
  notes?: ReviewBulkNote[];
  processed: number;
}

export interface ReviewBulkRequest {
  action: 'approve' | 'reject';
  /** At least one of kind / ids must be set — the backend refuses an unscoped
   *  bulk over the entire queue. */
  kind?: string;
  ids?: string[];
  /** Per id in `ids`: the updated_at the caller last read. A listed item that has
   *  changed since is skipped with REVIEW_ITEM_CHANGED. Refused with `kind`. */
  if_updated_at?: Record<string, string>;
  /** Items skipped for now: a kind-scoped action leaves them out. Only narrows. */
  exclude_ids?: string[];
}

export async function getReviewCount(): Promise<ReviewCount> {
  const response = await apiFetch(`${API_BASE}/review/count`, {
    timeoutMs: REVIEW_COUNT_TIMEOUT_MS,
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch review count');
  }
  const body = await response.json();
  const data = body.data ?? {};
  return {
    count: data.count ?? 0,
    by_kind: data.by_kind ?? {},
    applying: data.applying ?? 0,
    needs_attention: data.needs_attention ?? 0,
  };
}

/** How many pending items the classifier suggests each action for. */
export async function getReviewActionCounts(signal?: AbortSignal): Promise<Record<string, number>> {
  const response = await apiFetch(`${API_BASE}/review/count?by=action`, {
    signal,
    timeoutMs: REVIEW_COUNT_TIMEOUT_MS,
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch review count');
  }
  const body = await response.json();
  return body.data?.by_action ?? {};
}

export async function getReviewItems(
  filter: ReviewItemsFilter = {},
  // apiFetch has always accepted a signal; this function simply never plumbed
  // one through, so a lane that switched away kept its request running with no
  // way to cancel it. Same gap, same fix as getDedupCandidates.
  //
  // `timeoutMs` now DEFAULTS to REVIEW_ITEMS_TIMEOUT_MS and a caller may
  // override it. It was opt-in when this signature was added, deliberately
  // leaving the globally polled useReviewStore on the historical no-deadline
  // behaviour; that exemption is gone, because a poll with no deadline is
  // exactly the request that leaves the route spinning forever against a hung
  // server.
  opts?: { signal?: AbortSignal; timeoutMs?: number }
): Promise<ReviewItemsPage> {
  const params = new URLSearchParams();
  params.set('status', filter.status ?? 'pending');
  if (filter.kind) params.set('kind', filter.kind);
  if (filter.action) params.set('action', filter.action);
  // Trimmed here as well as server-side: a query of pure whitespace is a filter
  // for nothing, and sending it would spend a round-trip to be told so.
  if (filter.search?.trim()) params.set('q', filter.search.trim());
  if (filter.limit !== undefined) params.set('limit', String(filter.limit));
  if (filter.offset !== undefined) params.set('offset', String(filter.offset));
  const response = await apiFetch(`${API_BASE}/review/items?${params.toString()}`, {
    signal: opts?.signal,
    timeoutMs: opts?.timeoutMs ?? REVIEW_ITEMS_TIMEOUT_MS,
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to fetch review items');
  }
  const body = unwrapData<Partial<ReviewItemsPage>>(await response.json());
  return {
    items: body.items ?? [],
    count: body.count ?? 0,
    limit: body.limit ?? 0,
    offset: body.offset ?? 0,
    total: body.total ?? 0,
  };
}

/** POST /review/items/:id/approve → data.{item, note?}. `note` is present when the
 *  approve needs reading even though it succeeded: the apply is off so nothing ran, a
 *  restart-interrupted apply was finished, or the apply ran and reported warnings (a
 *  combine that left a file unattached). It is the same text the bulk result carries
 *  per item in `notes`, and the caller MUST show it. */
export interface ReviewApproveResult {
  item: ReviewItem;
  note?: string;
}

/** approveReviewItem approves a hold, optionally OVERRIDING its recommended action.
 *
 *  Omitting `action` means "do what the hold recommends" — but the backend refuses to
 *  default an `insufficient-evidence` hold (400), which is every hold written before
 *  2026-08-06, so the UI must send an explicit choice for those. The chosen action is
 *  persisted on the item, so an override survives to the later re-approve.
 *
 *  `ifUpdatedAt` is the item's `updated_at` as the UI rendered it. The server refuses
 *  with 409 REVIEW_ITEM_CHANGED when the item has changed since (a re-scan, another
 *  reviewer), so a decision is never made on a hold the reviewer did not see.
 *
 *  Errors carry the backend's own message and code (buildApiError reads `error` and
 *  `code`), so a refusal's reason reaches the reviewer intact instead of as "failed". */
export async function approveReviewItem(
  id: string,
  action?: string,
  ifUpdatedAt?: string
): Promise<ReviewApproveResult> {
  const request = {
    ...(action ? { action } : {}),
    ...(ifUpdatedAt ? { if_updated_at: ifUpdatedAt } : {}),
  };
  const response = await apiFetch(`${API_BASE}/review/items/${encodeURIComponent(id)}/approve`, {
    method: 'POST',
    ...(Object.keys(request).length
      ? { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(request) }
      : {}),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to approve review item');
  }
  const body = await response.json();
  return { item: body.data?.item, note: body.data?.note || undefined };
}

/** rejectReviewItem rejects a hold. `ifUpdatedAt` works as in approveReviewItem. */
export async function rejectReviewItem(id: string, ifUpdatedAt?: string): Promise<ReviewItem> {
  const response = await apiFetch(`${API_BASE}/review/items/${encodeURIComponent(id)}/reject`, {
    method: 'POST',
    ...(ifUpdatedAt
      ? {
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ if_updated_at: ifUpdatedAt }),
        }
      : {}),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to reject review item');
  }
  const body = await response.json();
  return body.data?.item;
}

/** abandonReviewApply moves a hold whose interrupted apply cannot be finished to
 *  needs_attention. Nothing in the library is undone: someone has to check what the
 *  apply changed, then approve or reject the hold. Refused with 409 for a running
 *  apply, an applied hold, or one under no interrupted apply. */
export async function abandonReviewApply(id: string): Promise<ReviewItem> {
  const response = await apiFetch(
    `${API_BASE}/review/items/${encodeURIComponent(id)}/abandon-apply`,
    { method: 'POST' }
  );
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to abandon the interrupted apply');
  }
  const body = await response.json();
  return body.data?.item;
}

export async function bulkReviewAction(req: ReviewBulkRequest): Promise<ReviewBulkResult> {
  const response = await apiFetch(`${API_BASE}/review/bulk`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  if (!response.ok) {
    throw await buildApiError(response, 'Failed to run bulk review action');
  }
  const body = await response.json();
  return body.data;
}

// --- Chapter review: books whose chapters are missing or doubtful ---

/** Why a book is listed (internal/chapterreview.Reasons), in display order. */
export const CHAPTER_REVIEW_REASONS = [
  'synthesized',
  'fake_markers',
  'single_chapter',
  'needs_titles',
  'coverage_mismatch',
  'legacy_unverified',
  'refused',
] as const;
export type ChapterReviewReason = (typeof CHAPTER_REVIEW_REASONS)[number];

export interface ChapterReviewRow {
  book_id: string;
  title: string;
  author?: string;
  reasons: ChapterReviewReason[];
  /** The source recorded on the stored set; 'none' when nothing is stored. */
  stored_source: string;
  /** What the player shows: 'synthesized' is one chapter per file. */
  effective_source: string;
  stored_chapter_count: number;
  /** Where the stored set's last chapter ends; 0 with no stored set. */
  stored_end_sec: number;
  markers_reason?: string;
  file_count: number;
  duration_sec: number;
  /** A found set that failed its check and was not stored. */
  refusal?: {
    review_item_id: string;
    attempted_source: string;
    reason: string;
    refused_at?: string;
  };
}

export interface ChapterReviewQuery {
  reason?: ChapterReviewReason;
  files?: 'single' | 'multi';
  search?: string;
  sort?: 'title' | 'duration' | 'files';
  order?: 'asc' | 'desc';
  limit?: number;
  offset?: number;
}

export interface ChapterReviewPage {
  items: ChapterReviewRow[];
  total: number;
  /** Matching books per reason, under every filter but the reason. */
  counts: Partial<Record<ChapterReviewReason, number>>;
}

/** GET /chapters/review (flat list envelope plus `counts`). */
export async function getChapterReview(
  query: ChapterReviewQuery = {},
  signal?: AbortSignal
): Promise<ChapterReviewPage> {
  const params = new URLSearchParams();
  if (query.reason) params.set('reason', query.reason);
  if (query.files) params.set('files', query.files);
  if (query.search) params.set('q', query.search);
  if (query.sort) params.set('sort', query.sort);
  if (query.order) params.set('order', query.order);
  if (query.limit) params.set('limit', String(query.limit));
  if (query.offset) params.set('offset', String(query.offset));
  const response = await apiFetch(`${API_BASE}/chapters/review?${params}`, { signal });
  if (!response.ok) throw await buildApiError(response, 'Failed to load the chapter review list');
  const body = unwrapData<Partial<ChapterReviewPage>>(await response.json());
  return { items: body.items ?? [], total: body.total ?? 0, counts: body.counts ?? {} };
}

// ---------------------------------------------------------------------------
// Repairs (the /review "Repairs" lane) -- /api/v1/repairs/*
//
// A fixer proposes per-row changes in a PLAN (an operation, repairs.plan); the
// reviewer picks rows and APPLIES them (repairs.apply). Both run as operations,
// so the POSTs answer 202 with an operation id and the caller polls it.
//
// 🔴 The apply endpoint is a PREVIEW unless the body carries `dry_run: false`
// (owner rule 2026-09-25: an omitted mode is a preview). startRepairApply
// therefore always sends the flag explicitly, in one spelling only.
// ---------------------------------------------------------------------------

/** Deadline on the repairs lane's own reads (fixer list, plan rows, op polls). */
export const REPAIRS_FETCH_TIMEOUT_MS = 30_000;

/** Server cap on one page of plan rows (the handler's MaxLimit). */
export const REPAIRS_ROWS_MAX_LIMIT = 500;

/** A pointer to a fixer's newest plan or apply run, with its summary. */
export interface RepairOpRef {
  operation_id: string;
  status: OperationV2Status;
  queued_at: string;
  completed_at?: string;
  /** Plan summary (completed plans only). */
  total?: number;
  applicable?: number;
  skipped_by_kind?: Record<string, number>;
  /** Apply summary (applies with a stored result). */
  dry_run?: boolean;
  by_outcome?: Record<string, number>;
  error?: string;
  /**
   * A plan the server started itself when an apply finished, to drop the rows the
   * apply wrote (not one the reviewer asked for).
   */
  after_apply?: boolean;
}

export interface RepairFixer {
  id: string;
  title: string;
  /** The full text, safety warnings included: shown in the fixer's header. */
  description: string;
  /** One plain sentence for the rail. Absent (an older server): the rail clamps the description instead. */
  summary?: string;
  /**
   * The header the fixer is listed under (a stable id) and its text. The server
   * sends the list already in display order (group, then rank), so the lane
   * draws a header wherever `group` changes and never re-sorts. Absent (an
   * older server): no headers.
   */
  group?: string;
  group_title?: string;
  /** Place inside the group, 1 first. Informational: the list order already follows it. */
  rank?: number;
  /**
   * Why the fixer's plan cannot be started from the lane: it needs params (an
   * export, a list of ids) only the API takes. Set: the lane shows an "API
   * only" badge and a disabled Run trial button with this text as the
   * explanation. Its existing plans stay readable and applicable.
   */
  api_only_reason?: string;
  /**
   * The form that collects the plan's params before a trial starts:
   * `audible_export` asks for an export file and a user.
   */
  input_form?: string;
  last_plan?: RepairOpRef;
  /**
   * The newest plan that COMPLETED. `last_plan` moves when a plan is enqueued, so
   * a queued, failed or dropped one hides the trial the reviewer was working
   * from; this one still names it.
   */
  last_completed_plan?: RepairOpRef;
  last_apply?: RepairOpRef;
  /** The newest finished plan has rows waiting for an apply. Absent on an older server. */
  ready?: boolean;
  /** The fixer only previews: the server refuses its apply (409) and the lane shows no Apply control. */
  plan_only?: boolean;
  /**
   * The caller holds every permission the fixer requires, so may read its plan
   * rows and start its trial or apply. `false`: the server left last_plan and
   * last_apply off and answers 403 to its rows. Absent (an older server) means
   * permitted; the server still decides.
   */
  permitted?: boolean;
}

/** Plan-row risk. The server writes `low` or `review`; anything else is shown as-is. */
export type RepairRisk = 'low' | 'review';

/**
 * Which rows of a stored trial to page: the applicable ones, every skipped
 * one, or the skipped rows of one kind (`skipped:<kind>`, a key of
 * `skipped_by_kind`) so each per-kind count opens the rows behind it.
 */
export type RepairRowsFilter =
  'applicable' | 'skipped' | 'owner_applicable' | `skipped:${string}` | `flag:${string}`;

// The row/plan/apply shapes are generated from the Go structs in
// internal/repairs/wire.go (tygo; `make generate-types`), so a renamed json tag
// is a compile error here rather than a runtime surprise. Aliased to the names
// the lane already imports.
export type { RepairApplyResult, RepairRow, RepairRowMember, RepairRowResult, RepairRowsPage };

export interface RepairOpStarted {
  operation_id: string;
  def_id: string;
  fixer_id: string;
  status: string;
  /** An identical request was already queued or running; this is that run. */
  deduped?: boolean;
}

export type RepairOutcome =
  | 'applied'
  | 'would_apply'
  | 'changed_since_plan'
  | 'partially_applied'
  | 'skipped_guard'
  | 'not_applicable'
  | 'failed'
  | 'aborted_standdown_lost'
  | 'retry_later'
  | 'owner_apply_refused'
  /** The apply was canceled (or timed out / was stopped) before this row was
   * finished: it was not applied, or it was stopped partway (some of a
   * multi-step row's writes may have landed). Nothing was settled for it, so a
   * later apply checks it again and finishes it. */
  | 'canceled_skipped';

export async function listRepairFixers(opts?: {
  signal?: AbortSignal;
  timeoutMs?: number;
}): Promise<RepairFixer[]> {
  const response = await apiFetch(`${API_BASE}/repairs`, {
    signal: opts?.signal,
    timeoutMs: opts?.timeoutMs ?? REPAIRS_FETCH_TIMEOUT_MS,
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to list repair fixers');
  const body = await response.json();
  const fixers = body?.data?.fixers;
  if (!Array.isArray(fixers)) {
    throw new Error('Unexpected response shape from GET /api/v1/repairs');
  }
  return fixers as RepairFixer[];
}

async function readRepairStarted(response: Response, what: string): Promise<RepairOpStarted> {
  if (!response.ok) throw await buildApiError(response, `Failed to start the ${what}`);
  const body = await response.json();
  const data = body?.data;
  if (!data?.operation_id) {
    throw new Error(`Server did not return an operation id for the ${what}`);
  }
  return data as RepairOpStarted;
}

/** POST /repairs/:fixer/plan -- start a trial (a plan). `params` are the fixer's own. */
export async function startRepairPlan(
  fixerId: string,
  params?: Record<string, unknown>
): Promise<RepairOpStarted> {
  const response = await apiFetch(`${API_BASE}/repairs/${encodeURIComponent(fixerId)}/plan`, {
    method: 'POST',
    ...(params
      ? { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(params) }
      : {}),
  });
  return readRepairStarted(response, 'repair trial');
}

/** GET /repairs/:fixer/plan/:op_id/rows -- one page of a completed plan. */
export async function getRepairPlanRows(
  fixerId: string,
  planOpId: string,
  query: {
    filter: RepairRowsFilter;
    offset: number;
    limit: number;
    rowClass?: string;
    /** Orders the whole list before it is paged. */
    sort?: { key: string; dir: 'asc' | 'desc' };
  },
  opts?: { signal?: AbortSignal; timeoutMs?: number }
): Promise<RepairRowsPage> {
  const params = new URLSearchParams({
    filter: query.filter,
    offset: String(query.offset),
    limit: String(Math.min(query.limit, REPAIRS_ROWS_MAX_LIMIT)),
  });
  if (query.rowClass) params.set('class', query.rowClass);
  if (query.sort) {
    params.set('sort', query.sort.key);
    params.set('dir', query.sort.dir);
  }
  const response = await apiFetch(
    `${API_BASE}/repairs/${encodeURIComponent(fixerId)}/plan/${encodeURIComponent(planOpId)}/rows?${params.toString()}`,
    { signal: opts?.signal, timeoutMs: opts?.timeoutMs ?? REPAIRS_FETCH_TIMEOUT_MS }
  );
  if (!response.ok) throw await buildApiError(response, 'Failed to load the repair plan rows');
  const body = await response.json();
  const page = body?.data;
  if (!page || !Array.isArray(page.rows)) {
    throw new Error('Unexpected response shape from the repair plan rows endpoint');
  }
  return page as RepairRowsPage;
}

/**
 * POST /repairs/:fixer/apply -- WRITE the chosen rows of a plan.
 *
 * Always sends `dry_run: false`: this is the lane's Apply button, and the server
 * treats an omitted flag as a preview that writes nothing.
 */
export async function startRepairApply(
  fixerId: string,
  planOpId: string,
  rowIds: string[]
): Promise<RepairOpStarted> {
  const response = await apiFetch(`${API_BASE}/repairs/${encodeURIComponent(fixerId)}/apply`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ plan_op_id: planOpId, row_ids: rowIds, dry_run: false }),
  });
  return readRepairStarted(response, 'repair apply');
}

/** Header the owner-apply endpoint requires (CSRF: no cross-site form can send it). */
export const REPAIRS_OWNER_APPLY_HEADER = 'X-Repairs-Owner-Apply';

/**
 * POST /repairs/:fixer/owner-apply -- the owner's own apply of ONE
 * owner-applicable row (database rows only). The server honours it only for
 * a Cloudflare Access sign-in as the configured owner (never a password or SSO
 * session, never an API key) from this page; getRepairOwnerStatus says first.
 */
export async function startRepairOwnerApply(
  fixerId: string,
  planOpId: string,
  rowId: string
): Promise<RepairOpStarted> {
  const response = await apiFetch(
    `${API_BASE}/repairs/${encodeURIComponent(fixerId)}/owner-apply`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', [REPAIRS_OWNER_APPLY_HEADER]: '1' },
      body: JSON.stringify({ plan_op_id: planOpId, row_id: rowId }),
    }
  );
  return readRepairStarted(response, 'owner apply');
}

/** Whether this sign-in may apply owner rows, and if not, why (in words). */
export interface RepairOwnerStatus {
  allowed: boolean;
  reason?: string;
}

/**
 * GET /repairs/owner-status. Owner rows are applied only from a Cloudflare
 * Access sign-in as the configured owner; the reason is shown on the row so
 * the owner learns why before clicking.
 */
export async function getRepairOwnerStatus(opts?: {
  signal?: AbortSignal;
}): Promise<RepairOwnerStatus> {
  const response = await apiFetch(`${API_BASE}/repairs/owner-status`, {
    signal: opts?.signal,
    timeoutMs: REPAIRS_FETCH_TIMEOUT_MS,
  });
  if (!response.ok) throw await buildApiError(response, 'Failed to read the owner status');
  const body = await response.json();
  const data = body?.data;
  if (!data || typeof data.allowed !== 'boolean') {
    throw new Error('Unexpected response shape from GET /api/v1/repairs/owner-status');
  }
  return data as RepairOwnerStatus;
}

/** Reads a finished repairs.apply operation's stored result. */
export async function getRepairApplyResult(opId: string): Promise<RepairApplyResult> {
  const { result_data } = await getOperationResult(opId);
  const r = result_data as Partial<RepairApplyResult> | string | null;
  if (!r || typeof r !== 'object' || !Array.isArray(r.rows) || typeof r.by_outcome !== 'object') {
    throw new Error('The repair apply finished but its result could not be read');
  }
  return r as RepairApplyResult;
}

export interface PendingFolder {
  id: string;
  title: string;
  author: string;
  folder: string;
  file_count: number;
  total_bytes: number;
  first_seen: string;
  state: 'pending' | 'processing' | 'failed';
  attempts: number;
  last_error: string;
}

export interface PendingPage {
  total: number;
  total_files: number;
  next: string;
  items: PendingFolder[];
}

export async function listPendingScans(
  after = '',
  limit = 50,
  signal?: AbortSignal
): Promise<PendingPage> {
  const query = new URLSearchParams({ after, limit: String(limit) });
  const response = await apiFetch(`${API_BASE}/library/pending?${query}`, { signal });
  if (!response.ok) throw new Error('Could not load pending folders.');
  // The chip renders on every Library visit, so a body that is not a pending
  // page (a proxy error page, an older server) must fail here as a load error
  // rather than crash the Library page on a missing count.
  const page = unwrapData<Partial<PendingPage> | null>(await response.json());
  if (
    !page ||
    typeof page.total !== 'number' ||
    typeof page.total_files !== 'number' ||
    !Array.isArray(page.items)
  ) {
    throw new Error('Could not load pending folders.');
  }
  return {
    total: page.total,
    total_files: page.total_files,
    next: page.next ?? '',
    items: page.items,
  };
}

export type HeldKind =
  | 'downloading'
  | 'recent'
  | 'unreadable'
  | 'missing_audio'
  | 'maybe_new'
  | 'unclear'
  | 'audio_check';

export interface HeldNote {
  kind: HeldKind;
  reason: string;
  /** The first files; file_count counts all. */
  files: string[] | null;
  file_count: number;
  books: { id: string; title: string; trashed: boolean }[];
}

/** Files a scan left out of the library, or a book organize did not copy in. */
export interface HeldImport {
  id: string;
  /** Empty for a book. */
  folder: string;
  book_id: string;
  title: string;
  author: string;
  notes: HeldNote[];
  since: string;
  last_tried: string;
}

export interface HeldPage {
  items: HeldImport[];
  total: number;
  needs: number;
  waiting: number;
}

export async function listHeldImports(
  opts: { show?: 'needs' | 'waiting'; limit?: number; offset?: number } = {},
  signal?: AbortSignal
): Promise<HeldPage> {
  const query = new URLSearchParams({
    show: opts.show ?? 'needs',
    limit: String(opts.limit ?? 50),
    offset: String(opts.offset ?? 0),
  });
  const response = await apiFetch(`${API_BASE}/library/held?${query}`, { signal });
  if (!response.ok) throw new Error('Could not load the files left out of the library.');
  return unwrapData<HeldPage>(await response.json());
}

/** Hides one entry until a scan finds something else there. */
export async function dismissHeldImport(id: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/library/held/${encodeURIComponent(id)}/dismiss`, {
    method: 'POST',
  });
  if (!response.ok && response.status !== 404) throw new Error('Could not hide this entry.');
}

export async function retryPendingScan(id: string): Promise<void> {
  const response = await apiFetch(`${API_BASE}/library/pending/${encodeURIComponent(id)}/retry`, {
    method: 'POST',
  });
  if (!response.ok)
    throw new Error(
      response.status === 409
        ? 'This folder is no longer failed.'
        : 'Could not start the scan. Refresh to check its status.'
    );
}
