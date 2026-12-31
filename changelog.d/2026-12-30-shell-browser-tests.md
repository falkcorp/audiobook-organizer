### Added

#### Browser tests for the shared web shell, run on every core pull request

New tests drive the example app in Chromium and WebKit: first-run setup and
sign-in, modules hidden by a version mismatch or switched off, six tabs sharing
one event stream over plain HTTP, and two apps on one host keeping separate
sessions. The new `core-e2e` job runs them with the existing bundle and
stale-build checks (#5937).
