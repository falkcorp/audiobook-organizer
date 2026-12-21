### Added

- A finished job now says what it did under its "success" chip in the
  operations bell, instead of a bare "success": "No update found (running
  v0.235.66)", "Checked 84 books: found 84 ASINs", "3 integrations checked:
  3 ok", "Removed 2 old diagnostics bundles", "12 new books, 4 updated from
  210 files in 9 folders". Core sets the line from the job's result when it
  finishes (`tasks.ResultSummarizer`, or the result's non-zero counts when a
  kind has no phrase of its own); batch and fixer jobs get "N of M items
  done" and "applied N" lines. Jobs that return no result yet still show a
  plain "success".
