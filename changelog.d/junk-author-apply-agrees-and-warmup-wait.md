### Fixed

- Rows the junk-author repair shows as ready can now be applied. Apply took
  some real-looking author names for junk that the preview had weighed as
  people, so it refused 109 rows as "changed since the plan" on every try
  (#5630).
- Library scans started right after a restart now wait for the in-memory index
  to finish loading, up to 45 minutes instead of 5, so they no longer stall
  half way through a slow start. Author book counts read directly from disk
  take two passes instead of one read per credit (#5626).
