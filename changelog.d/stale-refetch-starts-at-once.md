### Fixed

#### "Refetch stale books" no longer fails when the library is busy

The review page's stale refetch used to work out which books were stale while
the browser waited. On a busy server that took over two minutes, the browser
gave up, and no refetch was started. The button now starts the job at once and
the job picks the stale books itself, so a slow server or a page reload no
longer loses the request.
