### Fixed

- A metadata search whose request was cancelled before it started now reports
  every provider as cancelled, not only the first, so callers always get one
  outcome per provider.
