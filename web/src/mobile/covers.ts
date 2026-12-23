// file: web/src/mobile/covers.ts
// guid: cf3a011a-7703-4ed9-899e-896c76561250
//
// Where the phone screens load a book's cover from.

import type { Book } from '../services/api';

/**
 * The book's cover URL: a local path as is, a remote one through the server's
 * cover proxy, and the book's own cover file when no URL is stored (the same
 * rule as the desktop book page header).
 */
export function bookCoverSrc(b: Pick<Book, 'id' | 'cover_url'>): string {
  if (!b.cover_url) return `/api/v1/audiobooks/${encodeURIComponent(b.id)}/cover`;
  return b.cover_url.startsWith('/')
    ? b.cover_url
    : `/api/v1/covers/proxy?url=${encodeURIComponent(b.cover_url)}`;
}
