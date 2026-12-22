// file: web/src/components/review/PublishersPanel.tsx
// guid: dad45a77-f150-4840-8225-76ed19e43d1e

/**
 * The Publishers sub-view of Review → Authors: publishers written several ways
 * ("Tantor Audio" / "Tantor Media, Inc."). Merge starts a
 * books.dedup.publisher-merge run, which writes one name on every book; later
 * imports that use an old spelling get that name too.
 */

import { NameDupesPanel, type NameDupesConfig } from './NameDupesPanel';
import type { AuthorsLane } from './lanes/useAuthorsLane';
import { fetchPublisherGroups, startPublisherMerge } from './lanes/publishersReads';

const config: NameDupesConfig = {
  noun: 'publisher',
  intro:
    'Publishers written several ways. Pick or type the name to keep; it is written on every book, and new books that use an old spelling get it too. Undo from Activity.',
  exactMeans: 'spacing, case, accents, punctuation or an ending like Inc. or LLC',
  editableName: true,
  fetchGroups: async (signal, refresh) => {
    const res = await fetchPublisherGroups(signal, refresh);
    return { groups: res.groups, total: res.totalPublishers };
  },
  startMerge: (keepId, mergeIds, name) => startPublisherMerge(keepId, mergeIds, name),
};

export function PublishersPanel({ authors }: { authors: AuthorsLane }) {
  return <NameDupesPanel authors={authors} config={config} />;
}
