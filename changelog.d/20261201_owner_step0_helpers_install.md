### Added

#### `deploy/owner/install-step0-helpers.sh`: one owner script that puts the Step 0 path on the host

The R2 Step 0 path (listing and fixing the rows the cutover cannot convert after a first boot that refuses with
exit 78) needs the `cutover-blockers-list` / `-apply` root helpers, their sudoers lines and the owner scripts
that drive them. None of it reaches a host until precondition P6 runs, and the owner scripts had to be staged by
hand. The new script takes the deploy commit as `--pin`, checks it out in `~/aorg-owner/src`, copies that
commit's Step 0 owner scripts and a pinned `r2-p6-reinstall.sh` into `~/aorg-owner/`, and runs P6, which
installs the helper bundle and checks every grant. `--dry-run` stops at P6's own dry run. The R2 runbook's P6
section now starts from it. Tests: `scripts/tests/test_owner_scripts.py` (`InstallStep0Script`, Batman fixtures),
and the P6 tests share one fake Makefile constant.
