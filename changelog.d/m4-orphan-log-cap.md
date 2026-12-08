### Fixed

- The tasks cutover no longer writes one warning per leftover operation-log
  row it sets aside. A production-sized library can have millions of them, so
  the old behaviour flooded the system journal (and made the CI job that boots
  a production-shaped copy run out of memory). It now names the first 20 and
  logs the total.
