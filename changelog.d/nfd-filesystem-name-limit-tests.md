### Fixed

- Two path tests with very long Korean titles no longer fail on a
  filesystem that stores names decomposed (ZFS `normalization=formD`, as on
  the U1 CI pool). There a 255-byte Korean name grows past the 255-byte
  limit, so the tests now skip that one case with the reason instead of
  failing. Any other create failure still fails them.
