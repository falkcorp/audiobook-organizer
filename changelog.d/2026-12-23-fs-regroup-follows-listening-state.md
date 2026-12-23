### Fixed

#### Repairing chapter-per-folder books no longer strands listening progress or ABS item ids

The "Repair chapter-per-folder books" operation (`fs-regroup-xml`) retired fragment and duplicate shells without carrying anything a listener had on them. Each shell's position, progress and bookmarks stayed on a book the trash purge later removed, and an Audiobookshelf client (AudioBooth, Absorb) that had cached the shell's item id got a missing item. The repair-merged-user-state pass could not recover it either, because nothing recorded which book the shell went into.

The retire now carries each shell's state onto the book it joins before soft-deleting it, and redirects the shell's ABS item id there. A chapter's position is moved to where that chapter starts in the combined book. A finished chapter never marks the whole book finished. A shell whose state cannot be carried is kept, not retired. Each carry is journaled, so reverting the operation puts the progress back and clears the redirect, including for shells nobody had listened to.
