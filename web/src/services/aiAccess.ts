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
}

const ROUTE = '/api/v1/me/ai-access';

async function answer(resp: Response): Promise<AIAccess> {
  if (!resp.ok) throw await apiErrorFromResponse(resp, `HTTP ${resp.status}`);
  return unwrapData<AIAccess>(await resp.json());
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
