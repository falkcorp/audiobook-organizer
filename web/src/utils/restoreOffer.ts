// file: web/src/utils/restoreOffer.ts
// guid: b86b9074-a17a-44db-b400-ae1d97547a8e

import { ApiError } from '../services/apiError';
import type { RestoreFileRevertFailure, RestoreOffer } from '../services/api';

/** The restore offer in a run's stored result (GET /operations/:id/result), or null. */
export function parseRestoreOffer(resultData: unknown): RestoreOffer | null {
  if (typeof resultData !== 'object' || resultData === null) return null;
  const offer = (resultData as { restore_offer?: unknown }).restore_offer;
  if (typeof offer !== 'object' || offer === null) return null;
  const { point, taken_at: takenAt, reason } = offer as Record<string, unknown>;
  if (typeof point !== 'string' || point === '' || typeof takenAt !== 'string') return null;
  return { point, taken_at: takenAt, reason: typeof reason === 'string' ? reason : '' };
}

/** HH:MM in the viewer's locale, or '' when the stamp does not parse. */
export function formatPointTime(takenAt: string): string {
  const d = new Date(takenAt);
  if (Number.isNaN(d.getTime())) return '';
  return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
}

/** The 409 a restore answers when its file revert did not finish (nothing restarted). */
export function fileRevertFailure(err: unknown): RestoreFileRevertFailure | null {
  if (!(err instanceof ApiError) || err.status !== 409) return null;
  const data = err.data as Partial<RestoreFileRevertFailure> | undefined;
  if (!data || !Array.isArray(data.failures)) return null;
  return data as RestoreFileRevertFailure;
}

/** A readable line for a failed restore request or preview. */
export function restoreErrorMessage(err: unknown): string {
  if (err instanceof ApiError) {
    if (err.status === 401 || err.status === 403) {
      return 'Restoring needs an interactive owner or admin sign-in. An API key, or an account without admin access, is refused.';
    }
    if (err.status === 410) {
      return `This restore point is no longer available. ${err.message}`.trim();
    }
    return err.message;
  }
  return err instanceof Error ? err.message : 'The restore failed';
}
