// file: web/src/utils/reviewStatus.ts
// version: 1.0.0
// guid: 3e9b5a17-6d24-4c80-b1f7-2a8d0c4e6b93
// last-edited: 2026-11-29

/**
 * Review statuses that mean "metadata applied, stop asking": the owner's
 * "matched", the audio-confirmed apply, and the fetch's own "auto_filled".
 * Mirrors the server's metadata:applied (the review's `matched` chip excludes
 * auto_filled; this does not). The server owns the vocabulary; this is the one
 * client copy so a dialog does not count only "matched".
 */
const APPLIED_REVIEW_STATUSES: ReadonlySet<string> = new Set([
  'matched',
  'audio_confirmed',
  'auto_filled',
]);

export function isAppliedReviewStatus(status: string | null | undefined): boolean {
  return status != null && APPLIED_REVIEW_STATUSES.has(status);
}
