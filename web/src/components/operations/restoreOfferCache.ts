// file: web/src/components/operations/restoreOfferCache.ts
// guid: 2a685b4c-e2bc-4c5a-9b97-72091e128ce9

import { getOperationResult, type RestoreOffer } from '../../services/api';
import { parseRestoreOffer } from '../../utils/restoreOffer';

// One read of a run's offer per page load: the bell mounts a row action per
// finished run, and a run's offer does not appear after it ends.
const offerCache = new Map<string, Promise<RestoreOffer | null>>();

/** The run's restore offer, or null when it has none or its result cannot be read. */
export function readRestoreOffer(opId: string): Promise<RestoreOffer | null> {
  let hit = offerCache.get(opId);
  if (!hit) {
    hit = getOperationResult(opId)
      .then(({ result_data }) => parseRestoreOffer(result_data))
      .catch(() => null);
    offerCache.set(opId, hit);
  }
  return hit;
}

/** Test hook: forget every cached offer. */
export function clearRestoreOfferCache(): void {
  offerCache.clear();
}
