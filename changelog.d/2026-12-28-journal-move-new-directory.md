### Fixed

#### Moving the revocation journal to a new backup folder survives a power loss

When the backup folder changed to one that did not exist yet, the journal move
fsynced only the last folder it created, not the parents above it. A power loss
right after the move could lose the new folder, and the only copy of the journal
with it, while the location record already pointed there. The move now fsyncs the
parent of every folder it creates before it copies anything.
