- [ ] **HEAD-RUN-SHELLS** The behavior tests still drive the jobs' shared bodies
  through run shells named `*_head_test.go` (harness `internal/testutil/headops`).
  Move them onto the native kinds (as `runNatively` in `internal/server` does) and
  delete the harness.
- [ ] **SCAN-STANDDOWN-GRACE-SETTING** Nothing reads
  `scan_standdown_grace_seconds` since the jobs moved to core. Remove the setting, or
  give core's stand-down the same delay.
