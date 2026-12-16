### Fixed

- Review > Metadata: after Apply, the page now reloads at once with the next books instead of sitting empty until the whole apply job (file writes included) finished. The lane sends the books it just applied as `applying` on the review query, and the server counts them as applied under Hide applied; when the job ends the list is read again, so any book the job refused comes back. A progress bar shows while the page reloads.
