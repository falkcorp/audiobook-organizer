### Fixed

- The browser test for a lost live connection no longer fails at random. It cut
  the connection before the library page had loaded on a slow start, so the page
  had no loss to report as restored.
