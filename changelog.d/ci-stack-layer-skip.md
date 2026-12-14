### Changed

- On a lower layer of a pull-request stack, every PR workflow now skips its jobs (skipped checks count as passing) instead of the old Stack Guard cancelling them, so lower layers show green rather than red cancelled checks. Each workflow got a small `Stack layer` job that the rest of its jobs wait on; Stack Guard is gone.
