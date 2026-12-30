// file: web/src/components/inbox/sections.ts
// guid: 9ff09317-a648-4966-8aac-b70f5f834e30
//
// The unified review queue's sections: what each is called, what its cards are
// waiting on, and where the full view lives. The counts and the order come from
// GET /review/summary; an id this build does not know is not shown.

import { MOBILE_BASE } from '../../mobile/paths';
import { pagePaths, withQuery } from '../../lib/pagePaths';

export const SECTION_IDS = [
  'metadata',
  'needs_attention',
  'dupes',
  'regroup',
  'authors',
  'repairs',
  'held',
] as const;

export type SectionId = (typeof SECTION_IDS)[number];

export interface SectionInfo {
  label: string;
  /** What this section is waiting on, in one sentence, under its heading. */
  waiting: string;
  /** The section's full view on the desktop Review page (query string), if it has one. */
  lane?: string;
  /** Its full view in the phone app; without one the phone shows more cards in place. */
  phone?: string;
}

export const SECTIONS: Record<SectionId, SectionInfo> = {
  metadata: {
    label: 'Metadata matches',
    waiting: 'A match was found for each of these books. Nothing is written until you approve it.',
    lane: 'lane=metadata',
    phone: `${MOBILE_BASE}/review/metadata`,
  },
  needs_attention: {
    label: 'Needs attention',
    waiting: 'These stopped part-way or failed, and nothing retries them on its own.',
  },
  dupes: {
    label: 'Duplicates',
    waiting: 'Each pair looks like the same book twice. Linking them is your call.',
    lane: 'lane=dupes&band=CERTAIN',
    phone: `${MOBILE_BASE}/review/dupes`,
  },
  regroup: {
    label: 'Folder groups',
    waiting: 'The scan held these files back because grouping them wrongly would mix up books.',
    lane: 'lane=regroup',
    phone: `${MOBILE_BASE}/review/regroup`,
  },
  authors: {
    label: 'Authors & series',
    waiting: 'Each group looks like one name spelled several ways. A merge cannot be undone.',
    lane: 'lane=authors',
  },
  repairs: {
    label: 'Repairs',
    waiting: 'A check of the library finished and lists changes it will not make without you.',
    lane: 'lane=repairs',
  },
  held: {
    label: 'Not in the library yet',
    waiting: 'A scan found these files but left them out, or their audio did not pass the check before they are copied in.',
  },
};

export function isSectionId(id: string): id is SectionId {
  return (SECTION_IDS as readonly string[]).includes(id);
}

/** The section's full view for this shell, or undefined when it has none. */
export function fullViewPath(id: SectionId, phone: boolean): string | undefined {
  const s = SECTIONS[id];
  if (phone) return s.phone;
  return s.lane ? withQuery(pagePaths.review, s.lane) : undefined;
}
