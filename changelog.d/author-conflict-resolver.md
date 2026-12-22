### Fixed

#### Books whose records disagree about the main author can be repaired

A new repair, "Pick the right main author", handles books whose main author, credit list and stored author name do
not agree. It picks the author the applied Audible metadata lists (by Audible author id, then by name), then the one
the file tags name. Co-authors stay credited, ties and user-locked authors are held with the reason, and the apply's
revert puts every field back.

The author-id repair uses the same evidence. A book whose author record was deleted no longer goes to the next name in
its credit list, a merged author is followed to the record it was merged into, and credits that name a deleted author
are removed in the same write.
