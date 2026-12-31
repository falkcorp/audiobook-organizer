### Fixed

- **The restore button never appeared after a big failure.** The page that shows a job's result was set up before the restore point service existed and kept believing there was none, so it removed every restore offer. It now asks for the service each time.
