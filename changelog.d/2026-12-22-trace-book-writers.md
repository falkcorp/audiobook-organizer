### Fixed

#### The remaining jobs that change books now say what else they change

Twenty jobs that change books had not been checked for whether they also
change a book's cached search results or its "needs identifying" status. All
twenty are now checked. Fourteen of them do change those records, and now say
so, still waiting only for the books they are working on: the author merges
and the AI author fixes, moving an author to narrator, the narrator and
publisher merges, the series clean-up, the AI file-name parse, writing
metadata to files (all three ways), the format conversion to M4B, the folder
reconcile and emptying the trash of deleted books. The other six (building
the ISBN index, filling chapters, moving book signatures, pruning old book
snapshots, cleaning up trashed versions and resetting refused metadata
applies) were measured and change neither; the check now proves that.

The format conversion now locks the new M4B book from before it creates it,
so no other job can pick up that book while the conversion is still writing
it.

The duplicate merges now say that they change the sync ids that let other
devices follow a merged book, so they take turns with other jobs that change
those ids.

Every library repair now says that it may also change file rows, author
credits, listening progress, locked fields and its undo records, which its
writing tool can change. Before, the scheduler could run a repair beside
another job changing the same records.
