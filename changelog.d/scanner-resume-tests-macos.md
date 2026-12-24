### Fixed

- Two scanner resume tests no longer fail on macOS. Their fixture registered the
  import path under the temp directory's linked spelling and built the dirty
  folders under the resolved one. Scanner behaviour is unchanged.
