# file: core/Makefile
# guid: 9ab46d35-36d2-4a7e-8b04-cddc8030d483

# core's own Makefile (12 §12.3.11). It must run from an export of core/ alone
# (12 SC4) and, after the split, the core repo has nothing else, so every
# script a target here calls lives under core/scripts/ci/ and nothing reads a
# path above core/.

# The toolchain pin. It must equal the root Makefile's pin: the root guard
# scripts/check_toolchain_versions.py fails when they differ (12 SC10,
# 13 §13.2.2 item 2), and core's own toolchain-check reads it as the copy
# core/scripts/ci/check_core_toolchain.py compares the rest against. Commands
# and scripts never repeat the literal: they ask `make -s -C core print-toolchain`.
export GOTOOLCHAIN := go1.27.5

PYTHON ?= python3

.PHONY: print-toolchain ci ci-gates build vet test-short fmt-check fix-check tidy-check archtest exclude-check toolchain-check \
	errcheck-ratchet interface-width pprof-check mocks-check web-install web-test web-lint openapi-check openapi-regen \
	generate-api-client coverage-floor embed-check test-nightly version-check script-test hello-web hello-embed-test hello e2e \
	tools readiness apidiff-gate coverage coredoc coredoc-gate coredoc-check vulncheck

## print-toolchain: print the pin and nothing else (one line, e.g. goX.Y.Z).
print-toolchain:
	@echo $(GOTOOLCHAIN)

## ci: core's merge gate, the parts that exist at this point of R1.
##
## 09 §9.4 R1's CI classification decides what runs here and what runs from the
## root: per-module gates (build vet test-short fmt-check tidy-check, and the two
## ratchets over core's own baselines) run in both modules, `fix-check` runs
## here only, the rest of the root's `make ci` is root only. A gate whose subject
## core does not have yet (mocks-check) prints one "not applicable" line and
## exits 0; it fails loudly the moment its subject appears without the real
## check being wired, so "not applicable" can not outlive its reason. (web-test
## was one until core/web arrived, R1-30, and coverage-floor until the storage
## move, R1-23.)
##
## 12 §12.3.11's full list also has vet-darwin vet-integration staticcheck
## replace-check; each joins this target in the PR that creates its subject or
## script (the darwin and integration vets run over core from the root's
## `make ci` already, R1-02). version-check joined with R1-06, with script-test,
## which runs the unit tests of core's own CI scripts.
ci: ci-gates test-short coverage-floor
	@echo "core ci passed"

## ci-gates: every gate of `ci` except the short suite and the coverage floor
## over it. The root repo's core-ci.yml runs this: there core's short tests run
## in ci.yml's sharded core shards (scripts/ci/short_test_shards.py, core/K/C),
## and ci.yml's coverage job merges their profiles into coverage.out and runs
## coverage-floor. Until 2026-12-08 core-ci ran the whole suite a second time,
## in one unsharded `go test`, about 34 minutes on a 4-vCPU runner.
ci-gates: build vet fmt-check fix-check tidy-check archtest exclude-check toolchain-check errcheck-ratchet interface-width pprof-check mocks-check openapi-check web-lint web-test hello-embed-test embed-check version-check script-test coredoc-gate
	@echo "core ci gates passed"

build:
	go build ./...

vet:
	go vet ./...

## test-short: the -short suite under -race, writing coverage.out for
## coverage-floor (one pass: -race and -coverprofile together).
## TEST_SHORT_RACE is the race flag, `-race` unless overridden: core-ci.yml
## passes it empty in the root repo's merge queue (owner 2026-11-20), where
## the race detector does not run. -covermode=atomic is explicit so the
## profile has the same mode either way (it is -race's default).
##
## -timeout 40m is go test's limit for each test binary. It was 25m until
## 2026-12-02: examples/hello's boot crash matrix is CPU-bound under -race and
## the package took 1467 s, 1451 s and 1066 s on a 4-vCPU runner against 1500 s,
## then 1500 s on a loaded one (PR 5158). 40m gives the package 60
## percent more time than 1500 s and stays inside core-ci.yml's step limit (50 minutes, 60
## for the merge queue) with the build and vet that run before this target
## and the gates after it; a hung test now prints Go's goroutine dump at 40m
## instead of 25m. test-nightly has the same limit for the same reason.
TEST_SHORT_RACE ?= -race
test-short:
	go test ./... -short $(TEST_SHORT_RACE) -covermode=atomic -count=1 -timeout 40m -coverprofile=coverage.out

## test-nightly: everything -short skips (property tests and the rest), for
## nightly.yml's core jobs. Not part of ci.
##
## NIGHTLY_PART=<name> runs one part of it: a name with a NIGHTLY_PKGS_<name>
## list below runs those packages, and `rest` runs every package no list names,
## so a new package is never left out. Empty runs everything. The lists hold the
## CPU-bound packages: on one 4-vCPU runner they competed with each other, and
## examples/hello took 1228 s one night and passed 1500 s the next with no
## failing test (2026-12-22).
NIGHTLY_PART ?=
NIGHTLY_PKGS_hello := ./examples/hello/...
NIGHTLY_PKGS_archtest := ./archtest/...
NIGHTLY_PKGS_crash := ./coretest/... ./internal/executor/...
NIGHTLY_PKGS_LISTED := $(NIGHTLY_PKGS_hello) $(NIGHTLY_PKGS_archtest) $(NIGHTLY_PKGS_crash)
test-nightly:
	@set -e; \
	case "$(NIGHTLY_PART)" in \
	"") pkgs=./... ;; \
	rest) all="$$(go list ./...)"; listed="$$(go list $(NIGHTLY_PKGS_LISTED))"; \
		pkgs="$$(printf '%s\n' "$$all" | grep -vxF "$$listed")" ;; \
	*) pkgs="$(NIGHTLY_PKGS_$(NIGHTLY_PART))" ;; \
	esac; \
	if [ -z "$$pkgs" ]; then echo "test-nightly: no packages for NIGHTLY_PART=$(NIGHTLY_PART)"; exit 1; fi; \
	set -x; go test $$pkgs -race -count=1 -timeout 40m

## fmt-check: gofmt -l, excluding the npm trees (they ship .go files).
fmt-check:
	@unformatted=$$(gofmt -l . | sed 's|^\./||' | grep -Ev '^(web|examples/[^/]+/web)/' || true); \
	if [ -n "$$unformatted" ]; then \
		echo "not gofmt-clean:"; echo "$$unformatted"; exit 1; \
	fi

## fix-check: go fix -diff prints nothing (13 §13.3). Core only: the root has
## no go fix gate (03 §3.2 item 4).
fix-check:
	go fix -diff ./...

tidy-check:
	go mod tidy -diff

## archtest: the R1 and R4 guards (TestNoAppRequire, TestCoreImportsOnlyCore,
## NoInit over ./..., the engine self-tests, and the R4 layer guard in
## internal/archtest_layers_test.go).
archtest:
	go test -count=1 ./archtest/... ./internal/

## exclude-check: the genproto exclude check in core mode (03 §3.2 item 1):
## the present/misplaced scan of core/ and the core-mode workspace probe, run in
## a throwaway copy under a temp dir. "not applicable" until core's own graph
## reaches the requirer (Pebble, later in R1).
exclude-check:
	$(PYTHON) scripts/ci/check_genproto_exclude.py

## toolchain-check: core's own copies of the pin only (core/Makefile,
## core/tools/*/go.mod, core-ci.yml's go-version). Parity with the root pin is
## the root guard's job (12 SC10).
toolchain-check:
	$(PYTHON) scripts/ci/check_core_toolchain.py

## errcheck-ratchet: errcheck findings in core against core/.errcheck-baseline
## (one-way; core's own copy of the root script, so an export of core/ runs it).
errcheck-ratchet:
	@bash scripts/ci/check-errcheck-ratchet.sh

## interface-width: interfacebloat findings in core against
## core/.interface-width-baseline (one-way, core's own copy).
interface-width:
	@bash scripts/ci/check-interface-width.sh

## pprof-check: vet and run the pprof-tagged tests (no other gate compiles with
## -tags pprof). A package with no Pprof test just passes `go test -run`.
pprof-check:
	go vet -tags pprof ./...
	go test -tags pprof -run Pprof -count=1 ./...
	@echo "pprof-check: OK"

## mocks-check: core's mockery config, from the first core interface with a mock.
## Not applicable until core/.mockery.yaml exists; if it appears this target must
## be wired to check it first, so it refuses rather than passing.
mocks-check:
	@if [ -e .mockery.yaml ]; then \
		echo "mocks-check: .mockery.yaml exists but this target does not check it; wire it (09 §9.4 R1: mocks-check is per module)"; exit 1; \
	fi
	@echo "mocks-check: not applicable (no core/.mockery.yaml yet)"

## openapi-check: core/openapi/core.json is what core's own `hello openapi` emits
## (05-http-api §4.6). Runs before web-lint and web-test so a stale core.json fails
## core CI before the api-client generator reads it.
openapi-check:
	@sh scripts/ci/check_openapi_fresh.sh

## openapi-regen: rewrite core/openapi/core.json (the file the api-client generates from).
openapi-regen:
	go run ./examples/hello/cmd/hello openapi

## web-install: npm ci in core/web, exactly as locked (core/web's own lockfile).
## web-install also links examples/hello/web/node_modules to web/node_modules:
## hello's web package is a workspace member outside core/web, so resolution
## upward from it never reaches the hoisted node_modules (07 §7.3.1). The link
## is made here, not committed; a real directory in its place is refused, not
## deleted.
HELLO_WEB_MODULES := examples/hello/web/node_modules
web-install:
	cd web && npm ci --no-audit --no-fund
	@if [ -e $(HELLO_WEB_MODULES) ] && [ ! -L $(HELLO_WEB_MODULES) ]; then \
		echo "web-install: $(HELLO_WEB_MODULES) is not a symlink; remove it and rerun" >&2; exit 1; fi
	ln -sfn ../../../web/node_modules $(HELLO_WEB_MODULES)

## web-lint: core/web's type check, its ESLint (with the import boundary of 07 §7.3.1:
## nothing in core/web imports from outside it) and the generated client's freshness.
web-lint: web-install
	cd web && npm run typecheck && npm run lint
	cd web && npm run generate:check -w @mediacore/api-client

## web-test: core/web's npm workspace tests (vitest in every workspace; the
## api-client's generated-client coverage check is among them), after npm ci,
## then presets.test.mjs, which builds api-client, ui-kit and shell from a clean
## tree in the 07 §7.3.2 order (FE8-1), and check-singletons' own tests;
## then hello's web build over those packages and check-singletons over its
## sourcemaps (07 §7.18 "core/web CI: check-singletons.mjs").
web-test: web-install
	cd web && npm test --workspaces --if-present -- --run
	cd web && npm run test:presets
	cd web && npm run build -w hello-web && npm run check-singletons

## hello-web: core/web's packages in the 07 §7.3.2 order, then hello's web
## package into examples/hello/web/dist (06 §6.12), and the singleton check
## over its sourcemaps.
hello-web: web-install
	cd web && npm run build && npm run build -w hello-web
	cd web && npm run check-singletons

## hello-embed-test: hello's tests under -tags embed_frontend over the SPA
## hello-web just built: ui.FromFS parses Vite's real index.html and the
## served CSP hashes its real boot script (ui_embed_test.go).
hello-embed-test: hello-web
	go test -count=1 -tags embed_frontend -run 'TestUIBundle_RealDist' ./examples/hello/
	go build -tags embed_frontend ./examples/hello/...

## hello: the hello example with its embedded UI (ui_embed.go), bin/hello.
hello: hello-web
	go build -tags embed_frontend -o bin/hello ./examples/hello/cmd/hello

## e2e: the shell's Playwright suite (core/web/e2e) against bin/hello.
## E2E_BROWSERS=chromium runs one browser only.
E2E_BROWSERS ?= chromium webkit
e2e: hello
	cd web && npx playwright install $(E2E_BROWSERS) && npm run e2e -- $(addprefix --project=,$(E2E_BROWSERS))

## generate-api-client: regenerate @mediacore/api-client's src/generated/ from
## openapi/core.json (07 §7.8). `make -C core web-lint` fails when it is stale.
generate-api-client: web-install
	cd web && npm run generate -w @mediacore/api-client

## coverage-floor: core's coverage ratchet floor, from the storage move (R1-23;
## 12 §12.3 SC5, 09 §9.4 R1). The total of the coverage.out test-short wrote
## must not fall below .ci/coverage-floor.txt, so ci runs the suite once. The
## floor only rises: a PR that raises coverage raises it (ratchet-lower.yml's
## core entry, todo.d). SC5's 70 % / 60 % targets are the readiness report's,
## not this gate's. A missing profile, floor file or unreadable number fails.
coverage-floor:
	@if [ ! -f coverage.out ]; then echo "coverage-floor: coverage.out not found; run make test-short first"; exit 1; fi
	@if [ ! -f .ci/coverage-floor.txt ]; then echo "coverage-floor: .ci/coverage-floor.txt is missing"; exit 1; fi
	@total=$$(go tool cover -func=coverage.out | awk '$$1 == "total:" { sub(/%/, "", $$3); print $$3 }'); \
	floor=$$(tr -d '[:space:]' < .ci/coverage-floor.txt); \
	case "$$total" in ''|*[!0-9.]*) echo "coverage-floor: could not read the total coverage (got '$$total')"; exit 1;; esac; \
	case "$$floor" in ''|*[!0-9.]*) echo "coverage-floor: .ci/coverage-floor.txt is not a number (got '$$floor')"; exit 1;; esac; \
	if awk -v t="$$total" -v f="$$floor" 'BEGIN { exit !(t + 0 < f + 0) }'; then \
		echo "coverage-floor: core coverage $$total% is below the floor $$floor%"; exit 1; \
	fi; \
	echo "coverage-floor: core coverage $$total% meets the floor $$floor%"

## embed-check: every embed pattern of core resolves to a file, except a pattern
## naming a build output listed in scripts/ci/embed_build_outputs.txt (empty until
## hello's UI lands, 07 §7.6.3) that this tree has not built. core builds no
## image, so there is no .dockerignore or Dockerfile comparison here; the root's
## `make embed-check` judges core's packages against the Docker context too.
embed-check:
	$(PYTHON) scripts/ci/check_embed_outputs.py

## version-check: version.Version is at or above the newest recorded checkpoint,
## hello's MinCoreVersion is at or below it, and every @mediacore/* npm package
## carries it (12 §12.4.3). Fetches refs/core-checkpoints/* from origin when the
## tree has that remote; an export of core/ alone has none ("not applicable").
version-check:
	$(PYTHON) scripts/ci/check_core_version.py

## script-test: the unit tests of core's own CI scripts (core/scripts/ci/test_*.py).
## Nothing else discovers them: the root's python tests sweep scripts/ and
## .github/workflows/scripts/ only.
script-test:
	$(PYTHON) -m unittest discover -s scripts/ci -p 'test_*.py'

## tools: build the pinned tool binaries into core/bin (ignored by core/.gitignore),
## from the nested modules under tools/ (12 §12.3.11): apidiff and gorelease (SC1),
## govulncheck (SC9) and staticcheck (pinned like the root's tools/staticcheck;
## scripts/ci/check_module_skew.py compares the two). Nothing is written outside core/.
TOOLS_BIN := $(CURDIR)/bin

tools:
	GOBIN=$(TOOLS_BIN) go -C tools/apidiff install tool
	GOBIN=$(TOOLS_BIN) go -C tools/govulncheck install tool
	GOBIN=$(TOOLS_BIN) go -C tools/staticcheck install tool

## readiness: the split-readiness measurements that are reports, never merge gates
## (12 §12.3.11): SC1 apidiff-gate, SC5 coverage thresholds, SC6 coredoc-check,
## SC9 vulncheck. It writes only under $(READINESS_OUT): one JSON result per
## criterion, then readiness.json and readiness.md with the date and the commit.
## It exits 0 whatever the verdicts (each script runs with --report, so a criterion
## that is not met is recorded, not failed) and fails only when a script crashes.
## The root-side nightly job folds the report into
## docs/plans/platform-core/split-readiness.md through a PR (split-readiness.yml).
##
## SC1_FIRST_CHECKPOINT is the first checkpoint that counts (12 SC1): earlier
## checkpoints are reported but start no count. R2 (v0.233.0) shipped with the
## constant still at 0.1.0, so it recorded none; 0.2.0 is the first release after
## it that does, and the count starts there.
READINESS_OUT ?= $(CURDIR)/.ci/readiness
SC1_FIRST_CHECKPOINT ?= 0.2.0

readiness: apidiff-gate coverage coredoc-check vulncheck
	$(PYTHON) scripts/ci/readiness_report.py --out $(READINESS_OUT)

## apidiff-gate: SC1 over the newest four refs/core-checkpoints/* (core_api_gate.py).
apidiff-gate: tools
	$(PYTHON) scripts/ci/core_api_gate.py --apidiff $(TOOLS_BIN)/apidiff \
		--first-counting '$(SC1_FIRST_CHECKPOINT)' --out $(READINESS_OUT) --report

## coverage: SC5, go test -short -coverprofile over core, then the thresholds
## (total 70 %, every SDK package 60 %; core_coverage_by_package.py). The SDK test
## kits have no tests of their own by design and are measured through the tests
## that run them (core_kit_coverage.py, -coverpkg over their consumers). The tests run
## here without -race: this measures coverage, test-short gates the merge.
coverage:
	@mkdir -p $(READINESS_OUT)
	@status=0; \
	go test -short -count=1 -coverprofile=$(READINESS_OUT)/core.out ./... > $(READINESS_OUT)/core-test.log 2>&1 || status=$$?; \
	$(PYTHON) scripts/ci/core_kit_coverage.py --out $(READINESS_OUT) || status=$$?; \
	$(PYTHON) scripts/ci/core_coverage_by_package.py $(READINESS_OUT)/core.out --min 60 \
		--exclude 'kernel/|internal/|examples/' --kit-profile $(READINESS_OUT)/kits.out \
		--test-status $$status --out $(READINESS_OUT) --report

## coredoc: rewrite the generated reference under core/docs/reference/ (12 SC6):
## every config key, permission, storage owner, task kind, event topic, metric
## family and route core registers, read back from a zero-module boot. Run it
## and commit the result whenever a change adds, removes or changes one.
coredoc:
	go run ./internal/cmd/coredoc

## coredoc-gate: the merge gate over the same reference: fails when the
## committed files differ from what core registers (`make -C core coredoc`
## fixes it).
coredoc-gate:
	go run ./internal/cmd/coredoc -check

## coredoc-check: SC6 as a readiness report (coredoc_check.py runs the same
## -check and records the result).
coredoc-check:
	$(PYTHON) scripts/ci/coredoc_check.py --out $(READINESS_OUT) --report

## vulncheck: SC9, govulncheck ./... with the pinned binary (core_vulncheck.py).
vulncheck: tools
	$(PYTHON) scripts/ci/core_vulncheck.py --out $(READINESS_OUT) --report
