// file: web/src/components/inbox/heldWhy.ts
// guid: 8670280c-a094-43cc-8e7f-5be507e7b4e4

import type { HeldKind } from '../../services/api';

/** What each kind of left-out file means and what settles it. */
export const HELD_WHY: Record<HeldKind, string> = {
  downloading: 'Its download is not finished. The first scan after it finishes brings it in.',
  recent: 'It was written moments ago and the download client did not answer. The next scan looks again.',
  unreadable: 'Neither the tags nor the audio could be read. The next scan tries again; a broken file needs a new copy.',
  missing_audio: 'Part of the audio is missing, as in a download that never finished. It needs a complete copy.',
  maybe_new: 'It looks like audio the library already has, but it may be new.',
  unclear: 'The scan could not tell which book these files belong to.',
  audio_check: 'Its audio did not pass the check, so it was not copied into the library.',
  needs_metadata:
    'It needs metadata first. The next scan brings it into the library once a match is applied or its title, author or series is edited.',
};
