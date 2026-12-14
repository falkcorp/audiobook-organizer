### Fixed

- The nightly production-shaped boot test no longer reads the settings blob
  after the boot. Since F7-09 the first boot imports the library root into core
  and deletes the blob, so the test failed with "setting not found:
  config_blob". The test now reads the blob's root from the store copy before
  the boot. Also fixed two shellcheck warnings that turned the nightly Workflow
  Lint red.
