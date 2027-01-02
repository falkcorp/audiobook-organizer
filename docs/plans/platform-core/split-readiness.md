<!-- file: docs/plans/platform-core/split-readiness.md -->
<!-- guid: 54041305-9707-4448-b5af-133d66d4696a -->

# Split readiness

The repository split happens when every criterion SC1-SC10 of
[12 §12.3](../../specs/platform-core/12-repo-split.md) holds and the trigger T holds.
This file is the running record of the measurements that are reports, not merge gates.
It is written by the nightly `split-readiness.yml` job through a pull request (never a
direct push): the job runs `make -C core readiness` (SC1, SC5, SC6, SC9), then SC3 and SC8
from the root, and `scripts/ci/fold_split_readiness.py` rewrites only the two regions
between the marker comments below. Each night's full JSON and Markdown report is also
uploaded as the workflow artifact `split-readiness`. The job and this file are dropped at
cutover step 6 (12 §12.8.2).

SC2, SC7 and SC10 are merge gates (`make -C core ci`), SC4(a) is the export run of that
gate, SC4(b) reads `core-ci.yml` on `main`, and SC4(c) is the root's `module-skew` check;
none of them is measured here. Thresholds are OWNER-01's Q-G answer, accepted as proposed
(D15): SC1 is three consecutive API-stable checkpoints over six weeks, counted from the
checkpoint of release R2 (`SC1_FIRST_CHECKPOINT` in `core/Makefile`; unset, SC1 cannot be
met yet), and SC5 is 70 % total coverage and 60 % for every SDK package.

Statuses: PASS (the criterion holds), FAIL (it does not hold yet), N/A (its subject does
not exist yet, so it is unmeasured, not passed) and ERROR (the measurement could not run).

## Latest

<!-- readiness:latest:start -->
Night of 2027-01-02, commit `142a02fe6e31`.

| Criterion | Status | Measured |
|---|---|---|
| SC1 Public API stable across 3 consecutive core checkpoints | FAIL | 3 checkpoint(s) recorded, 4 needed for 3 pairs |
| SC3 Second consumer builds against core with nothing but a dependency on it | PASS | builds, vets and tests in example.com/mediacore-smoke; internal import refused |
| SC5 Coverage: total and per SDK package | PASS | total 83.8%, 0 of 67 SDK package(s) below 60% |
| SC6 Every core contribution point is documented | PASS | the generated reference matches what core registers |
| SC8 npm packages build and pack standalone | PASS | web/ builds against 3 packed @mediacore/* dependency(ies) |
| SC9 No known vulnerabilities in core's graph | PASS | govulncheck ./... found nothing |
<!-- readiness:latest:end -->

## History

<!-- readiness:history:start -->
| Date | Commit | SC1 | SC3 | SC5 | SC6 | SC8 | SC9 |
|---|---|---|---|---|---|---|---|
| 2027-01-02 | `142a02fe6e31` | FAIL | PASS | PASS | PASS | PASS | PASS |
| 2027-01-01 | `6f75082e7c86` | FAIL | PASS | PASS | PASS | PASS | PASS |
| 2026-12-28 | `4280677f3e0e` | FAIL | PASS | PASS | PASS | PASS | PASS |
| 2026-12-22 | `c9c3dccb2ab5` | FAIL | PASS | PASS | PASS | PASS | PASS |
| 2026-12-21 | `114cefcf8846` | FAIL | PASS | PASS | PASS | PASS | PASS |
| 2026-12-20 | `306a4696d42d` | FAIL | PASS | PASS | PASS | PASS | PASS |
| 2026-12-19 | `04e47911b16f` | FAIL | PASS | PASS | PASS | PASS | PASS |
| 2026-12-16 | `e582f4692a4d` | FAIL | PASS | PASS | PASS | PASS | FAIL |
| 2026-12-15 | `a38a62f6d986` | FAIL | PASS | FAIL | N/A | FAIL | FAIL |
| 2026-11-21 | `8a304b55cab5` | FAIL | PASS | FAIL | N/A | FAIL | FAIL |
<!-- readiness:history:end -->
