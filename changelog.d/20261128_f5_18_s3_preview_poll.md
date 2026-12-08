### Fixed

- A Preview run of the AI batch poll (`core.ai.batch-poll`) lists the batches and dispatches no handler. It used to reach `BatchPoller.Poll`, which reconciles records, claims and runs the completion handlers and journals them, whatever the run's mode. `BatchPoller.Pending` is the listing alone; `Polled` in a Preview result is how many batches a Live run would hand to a handler.
