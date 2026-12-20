### Fixed

- Activity page: a running job whose parent run had already finished (every
  chained scan-process batch is the child of the batch before it) was dropped
  from the panel, so the heading said "2 active" over a panel showing only
  Pending. Parent links now only nest rows inside the same section, the live
  section is titled **Running**, and the heading names running and pending
  counts apart ("1 running, 1 pending").
