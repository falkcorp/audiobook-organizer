### Fixed

- The operation registry's fake-store tests now wait on a `testing/synctest` clock instead of the wall clock.
- Added tests that fail if the clip-extraction, intro-transcribe or Open Library import goroutines capture a shared loop variable.
- The app-dir guard tests now report whether the app dirs changed during the test.
