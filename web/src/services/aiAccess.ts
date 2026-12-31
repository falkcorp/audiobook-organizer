// file: web/src/services/aiAccess.ts
// guid: 3c8f20b5-2f8b-475e-b119-28b74b2d437b

// What AI apps may do as the signed-in person (server: internal/server/mcp/access.go).

import { unwrapData } from '@mediacore/api-client';
import { apiFetch } from '../utils/apiFetch';
import { apiErrorFromResponse } from '../utils/signInRequired';

export interface AIAccess {
  /** The server lets AI apps connect at all. */
  enabled: boolean;
  path: string;
  /** Only the groups this person's role allows. */
  groups: { id: string; on: boolean }[];
  /** The stored choice is damaged, so everything is off until it is saved again. */
  unreadable?: boolean;
  /** This address has a sign-in page in front of it that a key cannot pass. */
  behind_sign_in?: boolean;
}

const ROUTE = '/api/v1/me/ai-access';

async function answer<T = AIAccess>(resp: Response): Promise<T> {
  if (!resp.ok) throw await apiErrorFromResponse(resp, `HTTP ${resp.status}`);
  return unwrapData<T>(await resp.json());
}

/** One book edit an AI app made as the signed-in person. */
export interface AIEdit {
  at: string;
  via?: string;
  book_id: string;
  title?: string;
  what: string;
}

export async function getAIEdits(): Promise<AIEdit[]> {
  return (await answer<{ edits: AIEdit[] }>(await apiFetch('/api/v1/me/ai-edits'))).edits;
}

export async function getAIAccess(): Promise<AIAccess> {
  return answer(await apiFetch(ROUTE));
}

export async function setAIAccess(groups: Record<string, boolean>): Promise<AIAccess> {
  return answer(
    await apiFetch(ROUTE, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ groups }),
    })
  );
}
