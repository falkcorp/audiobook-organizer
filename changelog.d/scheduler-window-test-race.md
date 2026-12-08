### Fixed

- A scheduler test (`TestRunWindow_ClosesMidRun`) no longer fails now and
  then in CI. It installed its test hooks after queuing the window run, and
  the running task executor could start the run first.
