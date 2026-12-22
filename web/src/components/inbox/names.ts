// file: web/src/components/inbox/names.ts
// guid: 1ec5ef01-e6e8-4622-9f59-7f265f650838
//
// Duplicate author and series names as one kind of card: which groups are a
// plain merge, what the merge keeps, and why the names were paired. The rule for
// which groups count is the server's (authorGroupMergeable in
// internal/server/review_summary.go); keep the two the same.

import type { AuthorDedupGroup, SeriesDupGroup } from '../../services/api';
import { NO_SERIES_CHOICES, planSeriesMerge, toSeriesGroup } from '../review/lanes/seriesGroups';

export interface NameEntry {
  id: number;
  name: string;
  /** Shown under the name: a series' author and books. */
  detail?: string;
}

export interface NameGroup {
  key: string;
  kind: 'author' | 'series';
  keep: NameEntry;
  merge: NameEntry[];
  bookCount?: number;
  why: string[];
  /** Something about the group argues against it being one name. */
  doubtful: boolean;
}

export function isMergeableAuthorGroup(g: AuthorDedupGroup): boolean {
  return (g.variants?.length ?? 0) > 0 && !g.is_production_company && !g.split_names?.length;
}

export function isMergeableSeriesGroup(g: SeriesDupGroup): boolean {
  return (g.series?.length ?? 0) > 1;
}

const plain = (s: string) =>
  s
    .normalize('NFKD')
    .replace(/[\u0300-\u036f]/g, '')
    .toLowerCase()
    .replace(/[^\p{L}\p{N}]+/gu, ' ')
    .trim();

/** Why two spellings were paired, and whether that is enough to call them one person. */
export function compareNames(keep: string, other: string): { text: string; same: boolean } {
  const a = plain(keep);
  const b = plain(other);
  if (a === b || a.replace(/ /g, '') === b.replace(/ /g, '')) {
    return { text: `"${other}" is the same name with different punctuation, spacing or case.`, same: true };
  }
  const aw = a.split(' ');
  const bw = b.split(' ');
  if ([...aw].sort().join(' ') === [...bw].sort().join(' ')) {
    return { text: `"${other}" is the same name in a different order.`, same: true };
  }
  if (aw.at(-1) === bw.at(-1) && aw[0]?.[0] === bw[0]?.[0]) {
    return {
      text: `"${other}" has the same surname and first initial, which two different people can share.`,
      same: false,
    };
  }
  return { text: `"${other}" is spelled close to "${keep}", but it is not the same name.`, same: false };
}

export function authorNameGroup(g: AuthorDedupGroup): NameGroup {
  const cmp = g.variants.map((v) => compareNames(g.canonical.name, v.name));
  return {
    key: `author-${g.canonical.id}`,
    kind: 'author',
    keep: { id: g.canonical.id, name: g.canonical.name },
    merge: g.variants.map((v) => ({ id: v.id, name: v.name })),
    bookCount: g.book_count,
    why: cmp.map((c) => c.text),
    doubtful: cmp.some((c) => !c.same),
  };
}

export function seriesNameGroup(g: SeriesDupGroup): NameGroup | null {
  const group = toSeriesGroup(g);
  const plan = planSeriesMerge(group, NO_SERIES_CHOICES);
  if (!plan) return null;
  const entry = (id: number): NameEntry => {
    const r = group.series.find((x) => x.id === id)!;
    const books = r.books.map((b) => b.title).filter(Boolean);
    return {
      id,
      name: r.name,
      detail: [r.authorName, books.slice(0, 3).join(', ')].filter(Boolean).join(' · ') || undefined,
    };
  };
  const why = [
    group.matchKind === 'subseries'
      ? 'One of these names is the other with a volume or sub-series added.'
      : 'These series have the same name once punctuation and case are ignored.',
  ];
  const authors = [...new Set(group.series.map((r) => r.authorName).filter(Boolean))];
  const mixed = new Set(authors.map(plain)).size > 1;
  if (mixed) {
    why.push(`They are credited to different authors (${authors.join(', ')}), so they may be different series.`);
  } else if (authors.length > 0) {
    why.push(`Both are credited to ${authors[0]}.`);
  }
  return {
    key: `series-${group.key}`,
    kind: 'series',
    keep: entry(plan.keepId),
    merge: plan.mergeIds.map(entry),
    why,
    doubtful: mixed || group.matchKind === 'subseries',
  };
}
