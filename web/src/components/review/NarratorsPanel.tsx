// file: web/src/components/review/NarratorsPanel.tsx
// guid: 01c58b1c-c418-4a67-bb02-3026bf90c7fa

/**
 * The Narrators sub-view of Review → Authors: narrator records that look like one
 * person. Merge starts a books.dedup.narrator-merge run.
 */

import { NameDupesPanel, type NameDupesConfig } from './NameDupesPanel';
import type { AuthorsLane } from './lanes/useAuthorsLane';
import { fetchNarratorGroups, startNarratorMerge } from './lanes/narratorsReads';

const config: NameDupesConfig = {
  noun: 'narrator',
  intro:
    'Narrator records that look like one person. Pick the name to keep; the others are folded into it on every book. Undo from Activity.',
  exactMeans: 'spacing, case, accents or punctuation',
  fetchGroups: async (signal, refresh) => {
    const res = await fetchNarratorGroups(signal, refresh);
    return { groups: res.groups, total: res.totalNarrators };
  },
  startMerge: (keepId, mergeIds) => startNarratorMerge(keepId, mergeIds),
};

export function NarratorsPanel({ authors }: { authors: AuthorsLane }) {
  return <NameDupesPanel authors={authors} config={config} />;
}
