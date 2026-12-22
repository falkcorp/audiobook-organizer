// file: web/src/components/inbox/useInboxNav.ts
// guid: 92080732-a027-4d83-ad1e-be9edc8c0ce8

import { useMemo } from 'react';
import { useLocation, useNavigate } from 'react-router';
import { bookPath } from '../../lib/pagePaths';
import { isMobilePath, MOBILE_BASE } from '../../mobile/paths';

export interface InboxNav {
  /** The queue is showing in the phone app, not the desktop Review page. */
  phone: boolean;
  openBook: (id: string) => void;
  /** Open the book with its other matches listed. Phone only: the desktop card has the ⋮ menu's search. */
  openMatches: (id: string) => void;
}

/** Where the queue's cards link to, which differs between the phone app and the desktop page. */
export function useInboxNav(): InboxNav {
  const navigate = useNavigate();
  const phone = isMobilePath(useLocation().pathname);
  return useMemo(() => {
    const path = (id: string) =>
      phone ? `${MOBILE_BASE}/book/${encodeURIComponent(id)}` : bookPath(id);
    return {
      phone,
      openBook: (id) => void navigate(path(id)),
      openMatches: (id) => void navigate(`${path(id)}?search=1`),
    };
  }, [navigate, phone]);
}
