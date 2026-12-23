### Fixed

#### Wikipedia and cover download failures are reported

A failed Wikidata call during a Wikipedia search was dropped, so a block looked like a book Wikidata knows nothing about, and the title-only result was cached. It is now a provider error: the bulk fetch records `fetch_error` with its cause and caches nothing.

A failed cover download now carries the host and status, and a dead link (404 or 410) is told apart from a failing host. The batch apply summary counts "cover link dead" and "cover download failed". The audible-fill result has `cover_not_found`, and dead links no longer stop the run as if the image host were down.

The cover proxy now logs a source that does not return the image, with the host
and status, and includes the status in its error.
