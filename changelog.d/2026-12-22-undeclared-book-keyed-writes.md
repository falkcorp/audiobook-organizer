### Fixed

#### Jobs now say when they touch a book's cached search results or its identification status

Several jobs changed a book's cached metadata search results, or its
"needs identifying" status, without telling the job scheduler. The scheduler
could then run them at the same time as a job that rewrites those same records
across the whole library, and one could undo the other's work. The affected
jobs were the metadata applies, organizing the library, the duplicate merges,
the author catalog refresh, the "Refetch lost metadata matches" repair and
every other library repair. Each now declares what it changes, and still waits
only for the books it is working on. The "Refetch lost metadata matches"
repair also says that it fills the shared answers saved from the metadata
providers, so it takes turns with the metadata fetches there. The author
catalog refresh now marks each book for identification only while it holds
that book. A new check fails the build when one of these jobs changes such
records without saying so, and when any new job that changes books does not
say it may change them too. The library scan and the folder import still do
not declare them; fixing that needs an owner decision. About twenty other
jobs that change books have not been checked yet; the new check lists them
so they can be fixed one by one.
