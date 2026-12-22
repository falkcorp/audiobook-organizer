// file: web/src/components/feedback/feedbackDraft.ts
// guid: 5d45e7b5-5051-4fa4-8c1c-117e9aad3977

import { STORAGE_KEYS } from '../../lib/storageKeys';
import type { FeedbackKind } from '../../services/feedbackApi';

/** What a person has typed and not yet sent. */
export interface FeedbackDraft {
  id: string;
  kind: FeedbackKind;
  message: string;
}

const KINDS: readonly FeedbackKind[] = ['problem', 'idea', 'question'];

/** One draft per account, so two people on one browser never see each other's. */
const keyFor = (userId: string) => `${STORAGE_KEYS.FEEDBACK_DRAFT}:${userId}`;

function newId(): string {
  const bytes = globalThis.crypto.getRandomValues(new Uint8Array(16));
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
}

export const emptyDraft = (): FeedbackDraft => ({ id: newId(), kind: 'problem', message: '' });

export function loadDraft(userId: string): FeedbackDraft {
  try {
    const d = JSON.parse(localStorage.getItem(keyFor(userId)) ?? 'null') as Partial<FeedbackDraft> | null;
    if (d && typeof d.id === 'string' && typeof d.message === 'string' && KINDS.includes(d.kind as FeedbackKind)) {
      return { id: d.id, kind: d.kind as FeedbackKind, message: d.message };
    }
  } catch {
    // Unreadable or blocked storage: start a new draft.
  }
  return emptyDraft();
}

export function saveDraft(userId: string, draft: FeedbackDraft): void {
  try {
    if (draft.message.trim() === '') localStorage.removeItem(keyFor(userId));
    else localStorage.setItem(keyFor(userId), JSON.stringify(draft));
  } catch {
    // Blocked or full storage: the open form still holds the text.
  }
}
