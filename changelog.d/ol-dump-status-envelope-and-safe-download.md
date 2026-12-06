### Fixed

#### Settings — Open Library panel showed "No data" over a full store

`getOLDumpStatus` returned the raw response body, but `/openlibrary/status` has
answered inside the `{data: …}` envelope since 2026-05-01, so the panel read
`status`, `uploaded_files` and `downloads` one level too high and showed every
dump as "No data" (prod held 55.6M editions, 15.0M authors, 40.7M works). The
start, upload and delete calls had the same problem, so the download/import
`operation_id` never reached the bell. All Open Library calls now unwrap
`body.data ?? body`.

#### Open Library dump download corrupted the existing dump when upstream had a newer one

`downloadFromURL` resumed by sending `Range` from the size of the existing dump
file, with no `If-Range`, and appended a 206 body to it. When a newer dump had
been published, the server returned the new dump's tail past the old file's
length: the result had exactly the new dump's size, was the old dump plus
garbage, and was reported complete in ~30 s (prod, 2026-12-06 00:57, all three
dumps). Downloads now go to `<dump>.part` with a sidecar recording the remote
file's strong ETag or Last-Modified; a resume sends it as `If-Range` and checks
`Content-Range`, a stale or unprovable `.part` restarts from zero, the finished
file is read through gzip end to end, and only then renamed over the dump. A bad
download no longer touches the dump an import last read.
