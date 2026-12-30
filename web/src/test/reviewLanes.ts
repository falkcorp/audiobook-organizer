// file: web/src/test/reviewLanes.ts
// guid: fbae1699-48a8-4f19-8ee6-36b13ab65a0c

import { screen } from '@testing-library/react';
import type { UserEvent } from '@testing-library/user-event';
import type { ReviewView } from '../components/review/reviewActions';

/** Goes to a review list the way a person does: through the menu, or back to the queue. */
export async function openLane(user: UserEvent, lane: ReviewView) {
  if (lane === 'all') {
    await user.click(screen.getByTestId('review-back'));
    return;
  }
  await user.click(screen.getByTestId('lane-menu'));
  await user.click(await screen.findByTestId(`lane-item-${lane}`));
}
