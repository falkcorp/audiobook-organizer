### Fixed

- The owner's **Apply** button on a repair row that only the owner may apply
  works again. It had answered "not available" since repairs moved to the shared
  job system. The click still needs a verified Cloudflare Access sign-in as
  `owner_email`, covers that one row, works once, and is noted in the undo log
  before anything is written. If the app restarts before the row is applied,
  nothing is written and the row can be applied again from a new trial.
