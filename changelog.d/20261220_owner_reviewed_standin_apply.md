### Fixed

#### Owner-picked applies of books searched by folder name

A book with a junk title ("01 of 14") is searched by its folder or file name,
so its candidate row always looked stale to the apply, even right after a
forced refetch, and the owner's pick was refused as `identity_stale`. A
review-page pin that saw the candidate now lifts that when the row was fetched
for the stand-in the book is searched by today, the same rule that already
covered transcription-found books. Unpinned and script applies are unchanged.
