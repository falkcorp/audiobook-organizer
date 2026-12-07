#!/usr/bin/env bash
# file: scripts/ci/run_production_shaped_store_r2.sh
# version: 0.2.0
# guid: 4f9a1d63-8e27-4b05-a6c8-2d7e50b3f19a
# last-edited: 2026-12-07
#
# The body of the `production-shaped-store-r2` job, shared by extraction-gates.yml
# (on the same triggers as production-shaped-store) and nightly.yml (every night)
# so the two cannot drift. It is the boot-time and scale gate for the store the
# R3 upgrade floor boots: the frozen R2 fixture (internal/books/testdata/r2store)
# grown to the owner's P1 counts. The R0-derived store of production-shaped-store
# (run_production_shaped_store.sh) cannot be booted past the floor, so this job
# is what keeps a full-library-scale boot test alive when R3-02e-1 deletes that
# one. It:
#   0. runs the row writer's own unit tests (only the one named free-text field of a
#      family grows, a source holding generated IDs is refused, the tasks stage
#      reads every fixture run through core and every clone it imports reads back
#      as a core run with its own log lines and plan rows);
#   1. runs the generator's own cell: the generator at a tenth of the P1 counts,
#      through the scale invariants (every family's count, every reference, a
#      boot that rewrites nothing) and the mutants that must break them, in about
#      a minute, so a generator that breaks an invariant fails here and not a
#      half hour later on the full-size store;
#   2. generates the full-size store with scripts/r2corpus/gen_r2_shaped_store.py;
#   3. boots the current build on a copy of it with
#      TestProductionShapedStoreR2_BootTime and writes boot_time.json;
#   4. runs the scale invariants on the full-size store.
# Each go test is required to print its own PASS line: a skipped, renamed or
# removed test makes `go test -run` exit 0.
# The environment names below are stable:
#   R2STORE_SHAPED_STORE  the generated store (set here)
#   R2STORE_SHAPED_OUT    where boot_time.json and generator_report.json go; the
#                         job uploads that directory as an artifact
# generator_report.json holds counts only (never row values).
set -euo pipefail

work="${RUNNER_TEMP:-${TMPDIR:-/tmp}}"
export R2STORE_SHAPED_STORE="${R2STORE_SHAPED_STORE:-${work}/r2-shaped-r2-store}"
export R2STORE_SHAPED_OUT="${R2STORE_SHAPED_OUT:-${work}/r2-shaped-r2-out}"
mkdir -p "$R2STORE_SHAPED_OUT"

df -h "$work" || true

# run_test <timeout> <-run regex> <expected PASS line prefix>...: runs the go test
# in $pkg (default internal/books) without a pipe (a pipe would hide go test's exit
# status), shows its result lines, and fails unless every expected
# "--- PASS: <name> " line is present.
run_test() {
  local timeout="$1" regex="$2"
  shift 2
  local rc=0 out
  out="$(go test ${tags:+-tags "$tags"} "${pkg:-./internal/books/}" -run "$regex" -count=1 -v -timeout "$timeout" 2>&1)" || rc=$?
  grep -E -- '^\s*(--- |PASS|FAIL|ok)|_test\.go:[0-9]+: ' <<<"$out" || true
  if [ "$rc" -ne 0 ]; then
    echo "$out"
    exit "$rc"
  fi
  local name
  for name in "$@"; do
    if ! grep -q -- "--- PASS: ${name} " <<<"$out"; then
      echo "::error::${name} did not run and pass (skipped, renamed or removed?)"
      exit 1
    fi
  done
}

# 0. The row writer's unit tests (a main package behind the r2corpus_shaped_r2 tag).
tags=r2corpus_shaped_r2 pkg=./scripts/r2corpus/shapedr2 run_test 10m '^Test(Pad|Namespace|Tasks|Plan|Torn|Report)_' \
  TestPad_OnlyTheNamedFieldGrows \
  TestPad_TypedFieldsAreNeverPadPoints \
  TestNamespace_GeneratedIDsAreRecognisedAndFixtureIDsAreNot \
  TestNamespace_ASourceHoldingGeneratedIDsIsRefused \
  TestPad_NeverCutsIntoASlotValue \
  TestTasks_FixtureRunsAreTemplates \
  TestTasks_EveryCloneIsACoreRun \
  TestPlan_AChildFamilyBeyondItsParentIsRefused \
  TestPlan_AShortfallIsAnError \
  TestTorn_ATornTemplateIsNeverCloned \
  TestReport_TasksCountsAreTheStore

# 1. The generator's cell. The mutant and refusal subtests prove the invariants
# can fail; the cell passes only when each of them passed.
R2STORE_SHAPED_GENERATOR_CELL=1 run_test 15m '^TestShapedR2Generator_Cell$' \
  TestShapedR2Generator_Cell \
  TestShapedR2Generator_Cell/fixture_holds_the_invariants \
  TestShapedR2Generator_Cell/generated_store_holds_the_invariants \
  TestShapedR2Generator_Cell/mutant_corrupt_reference_is_caught \
  TestShapedR2Generator_Cell/mutant_drop_family_is_caught \
  TestShapedR2Generator_Cell/mutant_orphan_run_rows_are_caught \
  TestShapedR2Generator_Cell/mutant_drop_api_key_index_is_caught \
  TestShapedR2Generator_Cell/unpinned_family_without_template_is_refused

# 2. The full-size store.
python3 scripts/r2corpus/gen_r2_shaped_store.py \
  --out "$R2STORE_SHAPED_STORE" \
  --report "${R2STORE_SHAPED_OUT}/generator_report.json"
test -s "${R2STORE_SHAPED_OUT}/generator_report.json"

df -h "$work" || true

# 3. The boot. It takes seconds to minutes; the timeouts here are backstops.
run_test 20m '^TestProductionShapedStoreR2_BootTime$' TestProductionShapedStoreR2_BootTime
test -s "${R2STORE_SHAPED_OUT}/boot_time.json"
cat "${R2STORE_SHAPED_OUT}/boot_time.json"

# 4. The scale invariants on the full-size store (scale 1: the job passes no
# --scale to the generator).
run_test 20m '^TestShapedR2Store_ScaleInvariants$' TestShapedR2Store_ScaleInvariants
