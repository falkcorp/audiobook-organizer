### Fixed

#### E2E mocks render the shell again

Since the F9-03 shell switch every E2E test stopped at the shell's first-run
"Set up" page or its module gate. The mocks now default to a set-up server with
authentication off (core reports `setup_required` whenever no user exists), and
they serve `/api/core/v1/modules` from the books module's generated manifest.
