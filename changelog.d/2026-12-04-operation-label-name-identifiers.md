### Fixed

- The Operations list now shows a plain label ("Backfill identifiers read from file and folder names") for the name-identifiers backfill instead of its raw id, which also turns the red Frontend Unit Tests job on main green.
- The CI path filter now treats every Go source, golden and Markdown file the frontend unit tests read (the kind-rename table, the query-grammar and review-query fixtures, the search and playlist sources, the search-syntax doc) as a frontend input, so a change to only one of them runs Frontend Unit Tests instead of skipping it. A new check in `scripts/tests/test_ci_classifier.py` scans the web tests for such paths and fails when one is not covered.
