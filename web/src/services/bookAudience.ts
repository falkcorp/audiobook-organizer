// file: web/src/services/bookAudience.ts
// guid: 5f96c3e6-6779-47d5-ba9b-16bec7a7a45a

// Who may see which books (server: internal/audience). The owner (users.manage)
// can hide any book from everyone else and set or clear a book's explicit flag;
// every user has their own "show explicit content" switch, which never reveals a
// book the owner hid.

import { apiFetch } from '../utils/apiFetch';
import { unwrapData } from '@mediacore/api-client';
import { apiErrorFromResponse } from '../utils/signInRequired';

/** One change to apply to a set of books. Unset fields are left alone. */
export interface BookAudienceChange {
  hidden_from_others?: boolean;
  explicit?: boolean;
  /** Drop the owner's explicit setting so the next Audible refresh sets it again. */
  reset_explicit?: boolean;
}

export interface BookAudienceResult {
  updated: number;
  not_found: string[];
}

/** POST /api/v1/audiobooks/audience (owner only; at most 1000 ids per call). */
export async function setBookAudience(
  bookIds: string[],
  change: BookAudienceChange
): Promise<BookAudienceResult> {
  const resp = await apiFetch('/api/v1/audiobooks/audience', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ book_ids: bookIds, ...change }),
  });
  if (!resp.ok) throw await apiErrorFromResponse(resp, `HTTP ${resp.status}`);
  const b = unwrapData<Partial<BookAudienceResult>>(await resp.json());
  return { updated: b.updated ?? 0, not_found: b.not_found ?? [] };
}

export interface ContentPreferences {
  /** The caller's own explicit-content switch. */
  show_explicit: boolean;
  /** The caller sees every book (the owner); the switch does not apply to them. */
  sees_everything: boolean;
}

const CONTENT_PREFS = '/api/v1/content-preferences';

export async function getContentPreferences(): Promise<ContentPreferences> {
  const resp = await apiFetch(CONTENT_PREFS);
  if (!resp.ok) throw await apiErrorFromResponse(resp, `HTTP ${resp.status}`);
  const b = unwrapData<Partial<ContentPreferences>>(await resp.json());
  return { show_explicit: !!b.show_explicit, sees_everything: !!b.sees_everything };
}

export async function putContentPreferences(showExplicit: boolean): Promise<ContentPreferences> {
  const resp = await apiFetch(CONTENT_PREFS, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ show_explicit: showExplicit }),
  });
  if (!resp.ok) throw await apiErrorFromResponse(resp, `HTTP ${resp.status}`);
  const b = unwrapData<Partial<ContentPreferences>>(await resp.json());
  return { show_explicit: !!b.show_explicit, sees_everything: !!b.sees_everything };
}
