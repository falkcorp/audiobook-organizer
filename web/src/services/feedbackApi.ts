// file: web/src/services/feedbackApi.ts
// guid: 2c8f6f2a-2820-407d-bfcb-8324589e8313

// The feedback form (server: internal/feedback). A report is stored on the
// server before the call returns; filing it for the owner happens after.

import { unwrapData } from '@mediacore/api-client';
import { apiFetch } from '../utils/apiFetch';
import { apiErrorFromResponse } from '../utils/signInRequired';

export type FeedbackKind = 'problem' | 'idea' | 'question';

export interface FeedbackReport {
  /** Names the draft: sending the same draft again is one report. */
  client_id: string;
  kind: FeedbackKind;
  message: string;
  /** The app page the form was opened on. */
  page: string;
}

/** POST /api/v1/feedback. */
export async function sendFeedback(report: FeedbackReport): Promise<void> {
  const resp = await apiFetch('/api/v1/feedback', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(report),
  });
  if (!resp.ok) throw await apiErrorFromResponse(resp, `HTTP ${resp.status}`);
}

export interface FeedbackStatus {
  waiting: number;
  oldest_waiting?: string;
  last_error?: string;
}

/** GET /api/v1/feedback/status (owner only). */
export async function getFeedbackStatus(): Promise<FeedbackStatus> {
  const resp = await apiFetch('/api/v1/feedback/status');
  if (!resp.ok) throw await apiErrorFromResponse(resp, `HTTP ${resp.status}`);
  return unwrapData<FeedbackStatus>(await resp.json());
}
