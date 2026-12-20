// file: web/src/lib/candidatePin.ts
// guid: 6959658d-ae41-468c-b55d-1fb146b8b723
//
// The candidate pin every owner apply sends (api.CandidatePin). Kept out of
// the review lane so the phone app can pin an apply without pulling the whole
// lane into its bundle.

import type { CandidatePin, MetadataCandidate } from '../services/api';

/**
 * The pin for the candidate a row is showing. Every apply button on the review
 * page IS the owner's review (owner ruling 2026-09-27), and the pin is how the
 * server knows the candidate it applies is the one that was shown (see
 * api.CandidatePin). contentHash is the row's server-issued candidate_hash;
 * the identity fields ride along so a refusal can name what changed. origin
 * is 'row' for the single-row Apply and 'review_bulk' for the bulk buttons.
 */
export function pinOfCandidate(
  c: MetadataCandidate,
  contentHash: string,
  origin: CandidatePin['origin'] = 'row'
): CandidatePin {
  const pin: CandidatePin = {
    origin,
    content_hash: contentHash,
    source: c.source,
    title: c.title,
  };
  if (c.author) pin.author = c.author;
  if (c.asin) pin.asin = c.asin;
  if (c.isbn) pin.isbn = c.isbn;
  if (c.isbn10) pin.isbn10 = c.isbn10;
  if (c.isbn13) pin.isbn13 = c.isbn13;
  return pin;
}
