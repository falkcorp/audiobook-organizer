### Fixed

- Library scans queue AI filename parsing as its own job again. Since the move to the new
  job system the queue was never connected, so each scan did the AI calls itself and
  stayed running, blocking other work, until they were done.
