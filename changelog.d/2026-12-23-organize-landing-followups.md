### Fixed

#### A stranded rename temp is resumed only when its content hash matches

A file left at a `.tmp-rename` path by an interrupted rename was resumed when its size matched the row. It must now hash to the file hash the row records. A row with no hash, or a different digest, refuses the rename and leaves the temp in place for an operator.

#### An abandoned rename temp beside a present source stops the rename

Only the old fixed temp name was checked, so a nonce-named temp was renamed past and orphaned. Any abandoned temp for the target now refuses the rename. A temp that a running rename still owns is left to that rename.

#### A move that cannot be verified no longer leaves an orphan file

The exclusive move removed the source and only then checked the destination, so a failed check left a published file that no rollback knew about. It now checks the destination while the source still exists, and takes the new name back if the check fails.

#### Organize no longer fails when a concurrent rollback removes its target folder

A rollback removes a target folder it finds empty, which could be the one another worker had just created. The worker now creates it again and places the file once more, in organize, rename and in-place moves.

#### A scan during an organize can no longer put a source path on the organized version

The file rows are read once to copy and again to write the organized version. A row added, restored from missing, or repointed in between was copied with its source path. The organize now fails for that book, removes the copy it made, and succeeds on the next run.
