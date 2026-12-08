# file: Makefile
# version: 2.56.2
# guid: c1d2e3f4-g5h6-7890-ijkl-m1234567890n
# last-edited: 2026-12-05

BINARY := audiobook-organizer
ROOT_DIR := $(shell git rev-parse --show-toplevel 2>/dev/null || pwd)
WEB_DIR := $(ROOT_DIR)/web
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo 'dev')
LDFLAGS := -X main.version=$(VERSION)
# Pin the Go toolchain for EVERY target in this file and in the `-include`d
# Makefile.local (exported make variables become environment variables for all
# recipes, including those defined in the included file).
#
# Why a pin at all: GOTOOLCHAIN's default (`auto`) only ever upgrades to a NEWER
# toolchain than the `go` directive in go.mod — it never steps DOWN, so a
# developer machine with a newer default `go` silently builds with something CI
# never tested. Hit for real on 2026-08-24, when `make deploy-debug` died in
# `build-linux-debug` because github.com/cockroachdb/swiss (via pebble) linked
# runtime internals that Go 1.27 removed. That blocker is history: pebble v2.1.7
# pulls a swiss that no longer uses //go:linkname, and the repo moved to 1.27 on
# 2026-09-01.
#
# `:=` (not `?=`) is deliberate: a makefile assignment beats an inherited
# environment variable, so a stale `GOTOOLCHAIN=local` in a developer's shell
# cannot silently re-break the build.
#
# The literal is intentional rather than derived from go.mod: the `go` directive
# may legally be two-component (`go 1.27`), and `go1.27` is not a valid
# toolchain name. Drift in the direction that matters is self-detecting — if
# go.mod ever requires more than this pin, Go refuses loudly with
# "go.mod requires go >= X (running go1.27.1; GOTOOLCHAIN=go1.27.1)".
#
# When bumping, move every pin together: this line, go.mod's `go` directive,
# `.envrc` (direnv users), and the `golang:` builder stage + digest in
# `Dockerfile` and `Dockerfile.build-cgo`. `grep -rn 'go1\.27\|1\.27' Makefile
# .envrc Dockerfile* go.mod` lists them.
#
# There is deliberately no `GOEXPERIMENT := jsonv2` any more: encoding/json/v2
# is GA and the default in Go 1.27 (the opt-out is GOEXPERIMENT=nojsonv2), so
# the pin that every build path carried from 1.25/1.26 would only document a
# requirement that no longer exists.
export GOTOOLCHAIN := go1.27.4

# The Go modules of this repository (03 §3.2 item 4). A nested go.mod ends the
# `./...` pattern, so `go build ./...` from the root never reaches core/: every
# target that is genuinely per-module (build, vet, test-short, staticcheck,
# fmt-check, tidy-check) loops over this list. core/ is the nested module
# github.com/falkcorp/mediacore, required by the root through `replace => ./core`
# (never through a go.work: CLAUDE.md). Which other make ci prerequisites and CI
# jobs become per-module is R1's classification table (09 §9.4), not this list.
GO_MODULE_DIRS := . core

# Overridable deployment variables (set in Makefile.local or via environment)
DEPLOY_HOST ?=
DEPLOY_BIN  ?=
# Path of the main Pebble store on DEPLOY_HOST (the --db / DATABASE_PATH
# value); required by rollback.
DEPLOY_DB   ?=
# Base URL of the deployed server (e.g. https://192.0.2.10:8484); rollback
# waits on $(DEPLOY_URL)/health for "ready":true after its restart. Unset, it
# is derived when used (`?=` is recursive, so Makefile.local's values count):
# API_URL with a trailing /api/v1 removed if API_URL is set, otherwise
# https://<DEPLOY_HOST without any user@>:8484. The DEPLOY_HOST form only
# works when that name resolves for curl on this machine: an ssh alias from
# ~/.ssh/config (Host/HostName) does not, so set DEPLOY_URL or API_URL then.
DEPLOY_URL  ?= $(if $(API_URL),$(patsubst %/api/v1,%,$(patsubst %/,%,$(API_URL))),$(if $(DEPLOY_HOST),https://$(lastword $(subst @, ,$(DEPLOY_HOST))):8484))
BACKUP_DIR  ?= $(CURDIR)/backups
# Seconds scripts/deploy-wait-ready.sh waits for "ready":true after a restart,
# counted from when the unit leaves `activating` (09 §9.4 R1): a first boot
# that migrates stays activating while its steps extend the start timeout, and
# that time is not counted. Raise it for a release whose first boot is slow
# after it is serving (R2's runbook: the measured first-boot time).
DEPLOY_READY_TIMEOUT ?= 300
# The systemd unit the rollback recipes stop, start and watch. It, DEPLOY_BIN
# and DEPLOY_DB must match the rollback helpers' config on the host
# (/etc/audiobook-organizer/rollback.conf), which also holds the state
# directory, the service user, the checkpoint directory and the archive
# directory (docs/system/deploy-and-gpu-ops.md, "Rollback helpers").
DEPLOY_UNIT ?= audiobook-organizer.service

# The local.conf `make deploy-release` uploads and deploy-env-check reads.
DEPLOY_LOCAL_CONF ?= deploy/local.conf
# The rollback guard (a variable so the recipe tests can run a mutated copy).
ROLLBACK_GUARD ?= scripts/storage_format_guard.py

# Generic build flags (owner decision D37). The committed Makefile owns these so
# every Makefile build target, including `make build-linux` (and so every
# deploy), ships the same tags and flags. The `go build` lines in the
# Dockerfiles, .goreleaser.yml and CI workflows are separate and do NOT use them
# (they set their own tags/flags). `pprof` compiles the profiling listener in,
# but it serves nothing unless ABK_PPROF_ADDR is set at runtime.
# They are defined ABOVE the `-include Makefile.local` line, so an assignment in
# Makefile.local is read after them and DOES override them (`:=` there wins);
# that would make the deploy build differ from everyone else's, so only do it
# on purpose.
# GO_LDFLAGS carries no `-s -w`: dev builds and `make build-api` stay unstripped
# so `govulncheck -mode=binary` (vulnerability-scan.yml) sees symbols. Only
# build-linux, the deploy artifact, adds GO_STRIP_LDFLAGS.
GO_BUILD_TAGS := pprof
GO_BUILD_FLAGS := -trimpath
GO_LDFLAGS := -X main.version=$(VERSION)
GO_STRIP_LDFLAGS := -s -w

# Include local overrides (not committed — see Makefile.local.example)
-include Makefile.local

.PHONY: all build build-api run run-api install clean help \
        web-deps web-install web-build web-typecheck web-dev web-test web-lint web-lint-memory \
        test test-short test-short-shard test-fixtures test-all test-all-short test-nightly test-frontend test-e2e test-e2e-demo \
        coverage coverage-check coverage-check-short ci \
        vet vet-darwin vet-integration test-schedparity mocks mockery-install mocks-check staticcheck staticcheck-install deadcode-install lint-deadcode-ratchet tasklint sdkguard bench-check pprof-check fmt-check \
        build-modules tidy-check genproto-exclude-root module-skew embed-check \
        docker docker-run docker-stop \
        release-dry-run release-snapshot version \
        build-mtls-bridge build-mtls-bridge-windows \
        manual-smoke smoke-create-books smoke-run-demo \
        rollback

# Default: full build (frontend + backend with embed)
all: build

## help: Show available targets
help:
	@echo "Build:"
	@echo "  make build          - Full build: frontend + Go binary with embedded UI"
	@echo "  make build-api      - Backend only (no embedded frontend, for quick iteration)"
	@echo "  make build-bench    - Backend + bench tooling (dedup-bench experiments)"
	@echo "  make run            - Full build then serve"
	@echo "  make run-api        - Backend-only build then serve (API endpoints only)"
	@echo ""
	@echo "Frontend:"
	@echo "  make web-deps       - Install web dependencies via scripts/ci/build_web.sh (stamp; web-install is an alias)"
	@echo "  make web-install    - Alias of web-deps"
	@echo "  make web-build      - Build frontend (outputs to web/dist)"
	@echo "  make web-typecheck  - Type-check frontend (TypeScript 7; npm run typecheck:ts6 for TS 6)"
	@echo "  make web-dev        - Start Vite dev server"
	@echo "  make web-test       - Run frontend unit tests"
	@echo "  make web-lint       - Lint frontend code"
	@echo ""
	@echo "Testing:"
	@echo "  make test           - Run Go backend tests (full — includes slow prop tests, ~15 min)"
	@echo "  make test-short     - Run Go backend tests in -short mode + coverage (slow prop tests skipped, ~8 min)"
	@echo "  make test-short-shard SHARD=k/N - Run shard k of N of the -short suite (CI matrix), writes coverage-k.out"
	@echo "  make test-all       - Run all tests: backend (full) + frontend"
	@echo "  make test-all-short - Run all tests: backend (-short) + frontend (for local ci)"
	@echo "  make test-nightly   - Run all tests including slow property tests (for nightly CI)"
	@echo "  make test-frontend  - Run frontend tests only"
	@echo "  make test-e2e       - Run Playwright E2E tests"
	@echo "  make coverage       - Generate coverage report"
	@echo "  make coverage-check - Verify 30% coverage threshold"
	@echo "  make sdkguard       - Assert pkg/plugin/sdk has no unexpected internal/ deps"
	@echo "  make bench-check    - Typecheck the //go:build bench code"
	@echo "  make pprof-check    - Vet + run the pprof-tagged tests (go vet/test -tags pprof)"
	@echo "  make fmt-check      - Assert every Go file is gofmt-clean"
	@echo "  make ci             - Fast CI: short tests + coverage (prop tests skipped)"
	@echo "  make audiobooth-decode - AudioBooth Swift decode proof (macOS, needs swift)"
	@echo ""
	@echo "Docker:"
	@echo "  make docker         - Build Docker image"
	@echo "  make docker-run     - Run with docker compose"
	@echo "  make docker-stop    - Stop docker compose"
	@echo ""
	@echo "Release:"
	@echo "  make version        - Show current version from git tags"
	@echo "  make release-dry-run - Test GoReleaser config without publishing"
	@echo "  make release-snapshot - Build snapshot release (no tag required)"
	@echo ""
	@echo "Setup:"
	@echo "  make install        - Install dependencies (npm)"
	@echo "  make clean          - Remove build artifacts"

## install: Install all dependencies
install: web-install

# --- Build targets ---
# The binary embeds the React frontend via //go:embed web/dist (build tag:
# embed_frontend). This requires web/dist to exist, so web-build runs first.
# Use build-api for quick backend iteration when you don't need the UI.

## build: Full build with embedded frontend
build: web-build
	@echo "🔨 Building $(BINARY) with embedded frontend..."
	@go build -tags "embed_frontend $(GO_BUILD_TAGS)" $(GO_BUILD_FLAGS) -ldflags="$(GO_LDFLAGS)" -o $(BINARY) .
	@$(MAKE) --no-print-directory build-modules
	@echo "✅ Built ./$(BINARY)"

## build-api: Backend-only build (no frontend, serves placeholder at /)
build-api:
	@echo "🔨 Building $(BINARY) (API only)..."
	@go build -tags "$(GO_BUILD_TAGS)" $(GO_BUILD_FLAGS) -ldflags="$(GO_LDFLAGS)" -o $(BINARY) .
	@$(MAKE) --no-print-directory build-modules
	@echo "✅ Built ./$(BINARY)"

## build-modules: `go build ./...` in every Go module except the root, whose
## binary build/build-api already compile. Core packages the binary does not
## import (archtest, say) are compiled only here.
build-modules:
	@for d in $(filter-out .,$(GO_MODULE_DIRS)); do \
		echo "🔨 go build ./... in $$d"; \
		go -C $$d build ./... || exit 1; \
	done

## build-bench: Build with bench tooling (dedup-bench experiments)
build-bench:
	@echo "🔨 Building $(BINARY) with bench tooling..."
	@go build -tags "bench $(GO_BUILD_TAGS)" $(GO_BUILD_FLAGS) -ldflags="$(GO_LDFLAGS)" -o $(BINARY) .
	@echo "✅ Built ./$(BINARY) (bench mode)"

## build-linux: Cross-compile for Linux amd64 (requires: brew install filosottile/musl-cross/musl-cross)
build-linux: web-build
	@echo "🔨 Cross-compiling for Linux amd64..."
	@mkdir -p dist
	@CC=x86_64-linux-musl-gcc GOOS=linux GOARCH=amd64 CGO_ENABLED=1 go build \
		-tags "embed_frontend fts5 native_taglib $(GO_BUILD_TAGS)" $(GO_BUILD_FLAGS) \
		-ldflags="$(GO_LDFLAGS) $(GO_STRIP_LDFLAGS) -linkmode external -extldflags '-static'" \
		-o dist/audiobook-organizer-linux-amd64 .
	@echo "✅ Built dist/audiobook-organizer-linux-amd64"

## run: Full build and serve
run: build
	@./$(BINARY) serve

## run-api: API-only build and serve
run-api: build-api
	@./$(BINARY) serve

# --- Frontend targets ---

## web-deps: Install web dependencies through the one entry point (scripts/ci/build_web.sh deps)
# The one place a build site gets its web dependencies: the core/web packages are
# installed and built first when core/web exists, then web/ is installed with
# `npm ci`, not `npm install`: CI installs the lockfile as-is, and `npm install`
# re-resolves it. A dependency bump whose lockfile CI accepted then broke every
# deploy at this step (ERESOLVE, 2026-11-03). To add or bump a dependency, run
# `npm install <pkg>` in web/ by hand and commit the lockfile.
#
# A stamp target (platform-core 07 §7.3.2): a no-op while both lockfiles, the
# script and every core/web package source are older than the stamp, so
# web-build, web-test, web-lint and web-typecheck pay for the install once, and
# two of them under `make -j` never run the install in the same directory at once.
# The stamp lives in node_modules, so deleting node_modules also forces a reinstall.
# GNU make has no `**`, hence the find over core/web/packages. It skips node_modules
# (packages ship `src/` directories there, which npm ci rewrites) and the built
# `dist/`, so the stamp tracks only the packages' own sources.
WEB_DEPS_STAMP := $(WEB_DIR)/node_modules/.web-deps.stamp
WEB_DEPS_INPUTS := $(WEB_DIR)/package-lock.json $(wildcard $(ROOT_DIR)/core/web/package-lock.json) \
	$(ROOT_DIR)/scripts/ci/build_web.sh \
	$(shell find $(ROOT_DIR)/core/web/packages -path '*/src/*' -type f -not -path '*/node_modules/*' 2>/dev/null)

web-deps: $(WEB_DEPS_STAMP)

$(WEB_DEPS_STAMP): $(WEB_DEPS_INPUTS)
	@echo "📦 Installing web dependencies (scripts/ci/build_web.sh deps)..."
	@sh $(ROOT_DIR)/scripts/ci/build_web.sh deps
	@mkdir -p $(dir $@) && touch $@
	@echo "✅ Web dependencies installed"

## web-install: Install web dependencies exactly as locked (alias of web-deps, which runs build_web.sh deps)
web-install: web-deps

## web-build: Build frontend (produces web/dist for embedding)
web-build: web-deps
	@echo "🌐 Building frontend..."
	@cd $(WEB_DIR) && npm run build
	@echo "✅ Frontend built (web/dist)"

## web-typecheck: Type-check the frontend with TypeScript 7 (tsc); TS 6 stays as `npm run typecheck:ts6`
web-typecheck: web-deps
	@echo "🔎 Type-checking frontend..."
	@npm run typecheck --prefix $(WEB_DIR)
	@echo "✅ Frontend type check passed"

## web-dev: Start Vite dev server (installs through web-install, the install half: no core/web build step of its own)
web-dev: web-install
	@cd $(WEB_DIR) && npm run dev

## web-test: Run frontend unit tests (single pass, no watch)
web-test: web-deps
	@echo "🧪 Running frontend tests..."
	@cd $(WEB_DIR) && npm run test -- --run
	@echo "✅ Frontend tests passed"

## web-lint: Lint frontend code
web-lint: web-deps
	@echo "🔍 Linting frontend..."
	@cd $(WEB_DIR) && npm run lint
	@echo "✅ Frontend lint passed"

## web-lint-memory: Scan for common memory leak patterns
web-lint-memory:
	@echo "🔍 Scanning for memory leaks..."
	@python3 scripts/check-memory-leaks.py
	@echo "✅ Memory leak scan complete"

# --- Testing targets ---

## test: Run Go backend tests (full — includes slow property tests)
## NOTE: -timeout 25m (vs the 10m default). internal/server alone runs ~421s
## WITHOUT -race; under -race it exceeds the 600s/package default and the run
## fails with "panic: test timed out after 10m0s". The per-test setup (Pebble +
## migrations) is write-heavy, and on macOS that write cost dominates: same
## commit, 532s with a normal TMPDIR vs 33.7s with TMPDIR on a RAM disk (35.5s
## on Linux) — see TODO-SRVTIMEOUT. The package is not CPU-slow. CI uses the
## -short variant which fits the default; this full target needs the headroom.
fixtures:
	@echo "🎧 Fetching audio test fixtures (archive.org, sha256-pinned)..."
	@python3 scripts/fetch_fixtures.py
	@echo "✅ Fixtures ready"

fixtures-check:
	@python3 scripts/fetch_fixtures.py --check

## audiobooth-decode: AudioBooth decode proof. Fetches the AudioBooth commit pinned in
## tests/audiobooth-decode/audiobooth.pin into the gitignored .cache/audiobooth, replays
## every app request against our ABS handlers to regenerate the fixtures, then decodes
## them through the app's own Swift models with `swift test`. Needs Swift 6.2+ (macOS);
## the Go half alone runs in `make test` / `make ci` without writing fixtures.
AUDIOBOOTH_DIR := $(ROOT_DIR)/tests/audiobooth-decode
audiobooth-decode:
	@command -v swift >/dev/null || { echo "❌ swift not found: the decode proof needs a Swift 6.2+ toolchain"; exit 1; }
	@swift --version 2>&1 | head -1
	@python3 scripts/audiobooth_decode_prep.py
	@rm -rf "$(AUDIOBOOTH_DIR)/fixtures" && mkdir -p "$(AUDIOBOOTH_DIR)/fixtures"
	@AUDIOBOOTH_FIXTURES_DIR="$(AUDIOBOOTH_DIR)/fixtures" go test ./internal/server/handlers/abs/ -run 'TestAudioBooth' -count=1
	@cd "$(AUDIOBOOTH_DIR)" && swift test

test: vet test-schedparity
	@echo "🧪 Running backend tests (full suite)..."
	@go test ./... -v -race -timeout 25m
	@echo "✅ Backend tests passed"

## test-fast: Full backend suite with TMPDIR on a RAM disk (H111, opt-in).
## The per-test Pebble+migration setup is write-bound: measured 532s for
## internal/server on a normal macOS TMPDIR vs 33.7s on a RAM disk (~15.8x).
## Creates/reuses a 3GB RAM disk at /Volumes/abo-test-ram (macOS) or uses
## /dev/shm (Linux). Test artifacts on it vanish at detach/reboot — the
## wrapper only sets TMPDIR for the test run, it never touches data paths.
## Remove the disk afterwards with: hdiutil detach /Volumes/abo-test-ram
test-fast: vet
	@echo "🧪 Running backend tests (full suite, RAM-disk TMPDIR)..."
	@bash scripts/with-ramdisk-tmpdir.sh go test ./... -v -race -timeout 25m
	@echo "✅ Backend tests passed (RAM-disk TMPDIR)"

## test-fast-short: -short variant of test-fast.
test-fast-short: vet
	@echo "🧪 Running backend tests (-short, RAM-disk TMPDIR)..."
	@bash scripts/with-ramdisk-tmpdir.sh go test ./... -short -race -timeout 25m
	@echo "✅ Short backend tests passed (RAM-disk TMPDIR)"

## test-short: Run Go backend tests in short mode — skips slow property
## tests (undo/playlist/dedup/etc.) that create per-iteration PebbleStores.
## Produces coverage.out as a side effect (consumed by coverage-check-short).
## Use for fast dev iteration and for sweep-style refactors where the
## primary gate is `go build ./...`. CI still runs the full suite.
##
## ONE pass, with -race and -coverprofile together. This used to be two full
## runs of the suite — once with -race, then again with -coverprofile — which
## cost almost exactly double for no benefit. Measured on an idle machine
## 2026-08-16: -race alone 493s, -coverprofile alone 473s, both together 500s.
## Combining is 466s cheaper per invocation (966s -> 500s, -48%) and only 7s
## more than -race by itself. Coverage is byte-identical either way (47.0%,
## 81950 profile lines), so the coverage-check-short floor is unaffected.
## -covermode=atomic is required with -race and was already in use.
##
## The second run also discarded its output (>/dev/null 2>&1), so a failure
## that happened only under the coverage run produced a silent non-zero exit
## with nothing to read. One pass removes that failure mode for free.
test-short: vet
	@echo "🧪 Running backend tests (-short — slow prop tests skipped, with coverage)..."
	@go test ./... -short -race -coverprofile=coverage.out -covermode=atomic -timeout 25m
	@for d in $(filter-out .,$(GO_MODULE_DIRS)); do \
		echo "🧪 Running short tests in $$d (no coverage: core's floor is its own, 09 §9.4)..."; \
		go -C $$d test ./... -short -race -timeout 25m || exit 1; \
	done
	@echo "✅ Short backend tests passed, coverage profile generated"

## test-short-shard: Run shard SHARD=k/N of the same short suite as test-short
## (same -short -race -covermode=atomic), writing coverage-k.out.
## ci.yml's go-test-short-shards matrix runs this with N=4 and its coverage job
## merges the four profiles (`short_test_shards.py --merge`) into coverage.out
## for coverage-check-short. scripts/ci/short_test_shards.py splits the heavy
## packages by test name, checks that every package and every listed test is
## assigned exactly once before running anything, and fails on an empty shard.
## `--plan` / `--check` on that script print the split without running tests.
##
## No `vet` prerequisite: ci.yml's go-vet-build job (Go Vet & Build) gates it, and each
## matrix shard would pay for it again. test-short is unchanged.
##
## SHARD_RACE is the race flag, `-race` unless overridden. ci.yml passes
## `SHARD_RACE=` (empty) in the merge queue (owner 2026-11-20): the race
## detector runs on pull requests, on pushes to main and in the nightly
## Woodpecker run (.woodpecker/race-nightly.yaml), not on the queued commit.
## The coverage profile is the same shape either way (-covermode=atomic), so
## the coverage job and its floor do not change.
##
## SHARD_TIMEOUT is go test's -timeout: 25m for every shard. It must stay
## inside ci.yml's 37-minute step limit together with the prelude before go
## test starts (compiling the split packages for `go test -list`), measured at
## up to 9m49s cold on a root shard and 10m57s cold on core/4 on 2026-11-28:
## 11 + 25 + the profile merge fits in 37 with about a minute to spare (core/4
## has a 50-minute step, see ci.yml), so a slow or hung split group (one
## package, one test binary) prints Go's goroutine dump instead of dying on the
## step limit. Root shards ran at 20m until #5095's first run (2026-11-28, run
## 46203471723): every call of a shard runs at once on four vCPUs, and in
## shard 2/4 internal/books/cutover's group 1 (TestRegisteredReach_Oracle,
## estimate 512 s) took 1132 s at that shard's contention of about 2.2x, 68 s
## short of 20m. The -timeout bounds each binary from its own start, not the
## shard's one `go test` over its whole packages, which go queues behind -p:
## that call is bounded only by the step limit (see the INVARIANT in ci.yml;
## a shard deadline that dumps first is F4-08 PR B). Cold, the core shard
## did not fit 37 minutes: run 46203471723's core/4 took 10m57s of prelude
## and its call was still running 26m16s later. ci.yml gives core/4 a
## 50-minute step until PR B removes it.
SHARD ?=
SHARD_RACE ?= -race
SHARD_TIMEOUT ?= 25m
# coverage-K.out for root shard K/N, coverage-core-K.out for core shard
# core/K/C (coverage-core-N.out for the single core/N).
SHARD_PROFILE = coverage-$(if $(filter core/%,$(SHARD)),core-$(word 2,$(subst /, ,$(SHARD))),$(firstword $(subst /, ,$(SHARD)))).out
test-short-shard:
	@if [ -z "$(SHARD)" ]; then echo "❌ usage: make test-short-shard SHARD=k/N"; exit 1; fi
	@echo "🧪 Running short backend tests, shard $(SHARD) (with coverage$(if $(SHARD_RACE),,; no race detector))..."
	@python3 scripts/ci/short_test_shards.py --shard $(SHARD) --out $(SHARD_PROFILE) -- -short $(SHARD_RACE) -covermode=atomic -timeout $(SHARD_TIMEOUT)
	@echo "✅ Short backend tests passed for shard $(SHARD): $(SHARD_PROFILE)"

## test-fixtures: Run, WITHOUT -short and with -race, every package whose
## tests skip under -short (a direct testing.Short() call, or a fixture helper
## such as internal/versionprimary/vptest that skips in its constructor).
## test-short and every Woodpecker test workflow pass -short, so before this
## target those tests -- the merge, undo and redirect state-machine tests on a
## real PebbleStore among them -- gated nothing; only the post-merge nightly
## ran them. The package list is discovered at run time by
## scripts/ci/fixture_test_packages.py, so a new short-skipped test is covered
## without editing this target. The script also RUNS the tests (--run): a
## package too heavy for one shard (internal/server, internal/plugins/maintenance)
## is split by test name into several `go test -run` processes that land in
## different shards (FIXTURE_JOBS caps the test binaries a shard runs at once,
## default the CPU count); see its docstring.
##
## FIXTURE_TIMEOUT is go test's per-process -timeout (default 25m).
## FIXTURE_SHARD=i/n runs shard i of n (ci.yml's fixture-tests matrix). The
## script fails on an empty list or an empty shard: `go test` with no package
## arguments would test only the module root and pass.
##
## No `vet` prerequisite: the CI jobs that run vet already gate it, and each
## matrix shard would pay for it again.
FIXTURE_SHARD ?=
FIXTURE_TIMEOUT ?= 25m
test-fixtures:
	@echo "🧪 Running short-skipped fixture tests without -short$(if $(FIXTURE_SHARD), (shard $(FIXTURE_SHARD)))..."
	@python3 scripts/ci/fixture_test_packages.py $(if $(FIXTURE_SHARD),--shard $(FIXTURE_SHARD)) --run -- -race -count=1 -timeout $(FIXTURE_TIMEOUT)
	@echo "✅ Fixture tests passed"

## vet: Run go vet across every package. Catches hand-written mock
## drift (the stubStore / PR #234 incident) before tests even compile.
vet:
	@for d in $(GO_MODULE_DIRS); do \
		echo "🔍 Running go vet in $$d..."; \
		go -C $$d vet ./... || exit 1; \
	done
	@echo "✅ go vet passed"

## vet-darwin: go vet every package of both modules for goreleaser's darwin target
## (GOOS=darwin CGO_ENABLED=0), WITHOUT the embed_frontend tag: web_embed.go's
## `//go:embed web/dist` fails on a tree with no built frontend and go vet has no
## -e, so no placeholder web/dist is ever created (03 §3.5.1 item 4; 09 §9.2.1).
## Catches a file that only compiles on linux, or only with cgo, before a release.
vet-darwin:
	@for d in $(GO_MODULE_DIRS); do \
		echo "🔍 Running GOOS=darwin CGO_ENABLED=0 go vet in $$d..."; \
		GOOS=darwin CGO_ENABLED=0 go -C $$d vet ./... || exit 1; \
	done
	@echo "✅ go vet (darwin, no cgo) passed"

## vet-integration: Compile-check every package of both modules with the
## integration build tag (no ffmpeg needed). No other gate builds -tags
## integration, so the integration tests rotted unnoticed once (the v1-queue
## deletion broke one).
vet-integration:
	@for d in $(GO_MODULE_DIRS); do \
		echo "🔍 Running go vet -tags integration in $$d..."; \
		go -C $$d vet -tags integration ./... || exit 1; \
	done
	@echo "✅ go vet -tags integration passed"

## test-schedparity: Run the schedule parity oracle (internal/books/schedule_parity_test.go:
## HEAD's scheduler beside core's over every scheduled kind) with the schedparity
## build tag. The oracle starts through the kernel's schedule stager, which
## core/kernel/schedparity_starter.go provides only under that tag; without it the
## tests skip. It runs in `make test` and `make ci`, in ci.yml's required Repo Guards
## job and in Woodpecker's test-native-taglib pipeline (internal/arch's
## TestScheduleParityTag_RunsWhereItBlocks fails when any of the four stops).
## The tag is for this target alone: no release or build target may pass it
## (core/archtest's TestScheduleParityTag_InNoReleaseBuild and internal/arch's
## TestScheduleParityTag_OnlyTestRunsPassIt fail if one does).
test-schedparity:
	@echo "🧪 Running the schedule parity oracle (-tags schedparity)..."
	@AO_SCHEDPARITY_REQUIRED=1 go test -tags schedparity -count=1 -timeout 25m -run '^(TestScheduleParity_AllDefinitions|TestCutover_NoCatchUpStorm)$$' ./internal/books
	@go -C core vet -tags schedparity ./kernel
	@echo "✅ Schedule parity oracle passed"

## mutate: Run mutation testing on ONE package (PKG=./internal/scanner/).
## Mutation testing answers the question a green suite cannot: would these
## tests actually FAIL if the code were wrong? It edits the source (flipping
## conditionals, removing statements), reruns the tests, and reports mutants
## that SURVIVED -- each survivor is a change no test noticed.
##
## PKG IS REQUIRED AND DELIBERATELY NOT DEFAULTED TO ./... . gremlins runs the
## package's whole test suite once per mutant; several suites here take 30s+
## (internal/server has hit its 600s timeout), so a repo-wide run is measured in
## hours, not minutes. Scope it to what you changed.
##
##   make mutate PKG=./internal/scanner/
##   make mutate PKG=./internal/server/handlers/abs/
##
## ⚠️ RUN FROM A WORKTREE, NOT THE PRIMARY CHECKOUT. gremlins copies the whole
## module directory once per worker. This module root is ~34GB because
## .worktrees/ sits inside it, so the default worker count projects to 340GB+ of
## copies -- that is how a --dry-run filled a 926GB volume on 2026-08-16. From a
## worktree the same copy is 1.8GB. scripts/run-mutation.sh REFUSES to run from
## the primary checkout, budgets the disk before starting, and kills the run if
## free space crosses the floor.
##
## Tunables (env): MUTATE_WORKERS (default 2), MUTATE_MIN_FREE_GB (60),
## MUTATE_FLOOR_GB (20).
##
## Install the pinned binary first: bash scripts/setup-gremlins.sh
mutate:
	@if [ -z "$(PKG)" ]; then \
		echo "PKG is required, e.g. make mutate PKG=./internal/scanner/"; \
		echo "   (repo-wide mutation runs take hours -- scope it to what you changed)"; \
		exit 2; \
	fi
	@command -v gremlins >/dev/null 2>&1 || { \
		echo "gremlins not installed. Run: bash scripts/setup-gremlins.sh"; \
		exit 1; \
	}
	@PKG=$(PKG) bash scripts/run-mutation.sh

## mutate-dry: List the mutants gremlins WOULD generate for PKG, without
## running any tests. Use it to size a run before committing to it, or to check
## that a package has mutable code at all.
##
## NOT free on disk: --dry-run skips the TEST RUNS, not the working-copy staging,
## so it goes through the same disk guard as a full run.
mutate-dry:
	@if [ -z "$(PKG)" ]; then \
		echo "PKG is required, e.g. make mutate-dry PKG=./internal/scanner/"; \
		exit 2; \
	fi
	@command -v gremlins >/dev/null 2>&1 || { \
		echo "gremlins not installed. Run: bash scripts/setup-gremlins.sh"; \
		exit 1; \
	}
	@PKG=$(PKG) bash scripts/run-mutation.sh --dry-run

## mutate-matrix: Run a HAND-AUTHORED mutation table against PKG.
## Requires TABLE=scripts/mutation-tables/<name>.muts and PKG=./internal/....
##
## Complements `make mutate` rather than replacing it. gremlins generates
## mutants from the syntax tree, which is the right tool for breadth but cannot
## express a mutation that is semantically wrong while being syntactically
## unremarkable — swapping the two arms of a census, for instance, is a valid
## program that silently inverts every number the code reports. You write that
## one in a line of a table; gremlins will never guess it.
##
## Cheap: no working-copy staging, so none of gremlins' disk hazards apply.
## It edits files in place and restores them with `git checkout --`, which is
## why it REFUSES to start on a dirty tree.
mutate-matrix:
	@if [ -z "$(PKG)" ] || [ -z "$(TABLE)" ]; then \
		echo "PKG and TABLE are required, e.g."; \
		echo "  make mutate-matrix PKG=./internal/plugins/maintenance/ TABLE=scripts/mutation-tables/missing-file-census.muts"; \
		exit 2; \
	fi
	@bash scripts/mutation-matrix.sh --pkg $(PKG) --table $(TABLE) $(MUTATE_MATRIX_ARGS)

## mocks: Regenerate mockery-managed mocks from .mockery.yaml.
## Run this after editing an interface listed in .mockery.yaml.
## Pinned mockery version: v3.8.0 (module github.com/vektra/mockery/v3).
## Install with `make mockery-install`. Mockery v2.x cannot regenerate
## these mocks: it does not support merging multiple interfaces into one
## shared output file (e.g. internal/books/store/mocks/mock_store.go), so
## running an older/newer mockery binary here will silently corrupt or
## truncate that file. If `make mocks` produces a huge, repo-wide diff,
## you are running the wrong mockery version — check `mockery version`.
mocks: mockery-install
	@echo "🎭 Regenerating mockery-managed mocks..."
	@$(MOCKERY)
	@echo "✅ Mocks regenerated"

## mockery-install: Build the pinned mockery into GOBIN from tools/mockery/go.mod.
## The module pins mockery v3.8.0 but raises golang.org/x/tools to v0.51.0:
## v3.8.0's own x/tools (v0.49.0) cannot read the export data go1.27.2 writes.
## Use this, never `go install github.com/vektra/mockery/v3@...`, which
## ignores the tools module and brings back the old x/tools.
## Every mockery call below uses $(MOCKERY), the binary this target just
## built, never whatever `mockery` is first on PATH: a Homebrew mockery
## reports the same v3.8.0 but carries the old x/tools.
MOCKERY := $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)/mockery

mockery-install:
	@go -C tools/mockery install tool
	@$(MOCKERY) version

## mocks-check: Verify committed mocks match what mockery would generate
## right now. Fails CI if someone edited an interface without re-running
## mockery. Pinned mockery version: v3.8.0 (see tools/mockery/go.mod).
## Backlog 5.9.
mocks-check: mockery-install
	@echo "🎭 Checking that committed mocks are up to date..."
	@$(MOCKERY) --log-level warn
	@if ! git diff --quiet -- ':(glob)internal/**/mocks/**' internal/ai/mock_*_test.go internal/metadata/mock_*_test.go; then \
		echo "❌ Committed mocks are stale. Run 'make mocks' and commit the result."; \
		git diff --stat -- ':(glob)internal/**/mocks/**' internal/ai/mock_*_test.go internal/metadata/mock_*_test.go; \
		exit 1; \
	fi
	@echo "✅ Mocks are up to date"

## (removed 2026-08-17) check-mock-fresh — deleted, not repaired. It claimed to
## catch a stale MockStore and could not: it ran `go generate
## ./internal/books/store/...` in a repo with ZERO //go:generate directives (mocks
## come from .mockery.yaml), so the regeneration was a no-op and the following
## `git diff --exit-code internal/books/store/mocks/` only ever detected a dirty
## worktree. Measured: add a method to the Store interface and leave the mock
## alone — the exact drift the docstring named — and it printed "Mock is fresh"
## and exited 0. Its own error message told you to run `make generate`, a target
## that does not exist. Coverage lost by removing it: none. Store/mock
## divergence is a COMPILE error via the assertions at
## internal/books/store/iface_assert.go:12 and internal/books/store/mock_store.go:30,
## `vet` (a test-short prerequisite) runs over every package, and `mocks-check`
## below regenerates from .mockery.yaml and diffs. All three go red on that same
## mutation. Do not reintroduce this target; add cases to mocks-check instead.

## staticcheck-install: Build the pinned staticcheck into GOBIN from
## tools/staticcheck/go.mod: v0.8.1 (2026.2.1, the newest release) with
## golang.org/x/tools raised to v0.51.0. The release's own x/tools cannot read
## the export data go1.27.2 writes ("export data version 5 is greater than
## maximum supported version 4", Woodpecker pipeline 703). Same fix as
## mockery-install; drop the x/tools override once a release carries >= v0.50.
STATICCHECK := $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)/staticcheck

staticcheck-install:
	@go -C tools/staticcheck install tool

## staticcheck: Run staticcheck, built by staticcheck-install.
#
# This used to SKIP with "staticcheck not installed" and let `make ci` continue,
# which meant the gate reported green on every machine that lacked the binary --
# indistinguishable, from the output, from a machine where it ran and passed.
# Three findings sat on main behind that skip. staticcheck is not run by the PR
# workflows either (ci.yml's go-lint job runs golangci-lint), so `make ci` is the
# only place it gates a change before merge. It now always builds the pinned
# binary first and runs that one, never whatever staticcheck is first on PATH.
staticcheck: staticcheck-install
	@for d in $(GO_MODULE_DIRS); do \
		echo "🔍 Running staticcheck in $$d..."; \
		(cd $$d && $(STATICCHECK) ./...) || exit 1; \
	done
	@echo "✅ staticcheck passed"

## tasklint: core/archtest/tasklint over core and books' task packages, the guards' self-tests, and the exemption ratchet (05-tasks §5T.8.4; a gate of make ci)
tasklint:
	@echo "🔍 Running tasklint..."
	@cd core && go test ./archtest/... -run 'TestTasklint_Core|SelfTest|TestArchtest_' -count=1
	@go test ./internal/books/ -run 'TestTasklint_' -count=1
	@echo "✅ tasklint passed"

## reconcile-paths: Build the reconcile-paths dry-run CSV tool
reconcile-paths:
	@echo "Building reconcile-paths tool..."
	@go build -o bin/reconcile-paths ./tools/cmd/reconcile-paths/
	@echo "Built: bin/reconcile-paths"

## sdkguard: Assert pkg/plugin/sdk has no unexpected internal/ dependencies
sdkguard:
	@echo "🔍 Running SDK guard (asserting no new internal/ deps in pkg/plugin/sdk)..."
	@go run ./tools/cmd/sdkguard/main.go
	@echo "✅ SDK guard passed"

## generate-ops: Regenerate web/src/generated/ops.ts from internal/operations/state
.PHONY: generate-ops ops-check
generate-ops:
	@go run ./tools/cmd/opsgen

## ops-check: Fail if web/src/generated/ops.ts is stale (run make generate-ops)
ops-check:
	@go run ./tools/cmd/opsgen -check

## generate-permissions: Regenerate web/src/generated/permissions.ts from internal/books/atoms.go
.PHONY: generate-permissions permissions-check
generate-permissions:
	@go run ./cmd/permsgen

## permissions-check: Fail if web/src/generated/permissions.ts is stale (run make generate-permissions)
permissions-check:
	@go run ./cmd/permsgen -check

## tygo-install: Build the pinned tygo into GOBIN from tools/tygo/go.mod (a nested
## module, like staticcheck/mockery/deadcode: a dev-time generator that must not
## put its dependencies in the root go.mod).
TYGO = $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)/tygo
.PHONY: tygo-install generate-types types-check
tygo-install:
	@go -C tools/tygo install tool

## generate-types: Regenerate web/src/types/generated/ from Go structs (tygo.yaml, run from the repo root)
generate-types: tygo-install
	@rm -f web/src/types/generated/*.ts
	@$(TYGO) generate

## types-check: Fail if web/src/types/generated is stale (run make generate-types)
types-check:
	@bash scripts/ci/check_generated_types.sh

## bench-check: Typecheck the //go:build bench code (nothing else did)
#
# Deliberately NOT the same as build-bench above, despite the near-identical
# name. build-bench links a real binary from the root package, so it is scoped
# to what main can reach and it writes ./$(BINARY) as a side effect — both are
# wrong for a gate. This target compiles ./... with no -o, so it typechecks
# every package carrying the tag whether or not main imports it. Today those
# sets happen to coincide (cmd and internal/server are the only two packages
# with bench-tagged files, and build-bench reaches both), so build-bench WOULD
# have caught the breakage below — it simply never ran anywhere.
#
# -gcflags=-e defeats Go's ~10-error cap so a breakage lists every call site in
# one run instead of dribbling them out across pushes.
#
# Why this exists at all: the bench files went four months without compiling.
# b6fe7c5a moved AuthorDedupGroup and FindDuplicateAuthors out of internal/
# server on 2026-04-18, updated internal/server/bench.go, and missed four call
# sites in cmd/. No build, local or CI, touched the tag until 2026-08-20.
bench-check:
	@echo "🔍 Typechecking bench-tagged code..."
	@go build -tags bench -gcflags=-e ./...
	@echo "✅ Bench check passed"

## pprof-check: Vet and run the pprof-tagged tests (no other gate compiles with -tags pprof)
pprof-check:
	@echo "🔍 Vetting and testing the pprof build tag..."
	@go vet -tags pprof .
	@go test -tags pprof -run Pprof -count=1 .
	@echo "✅ pprof check passed"

## fmt-check: Assert every Go file is gofmt-clean (verified nowhere until 2026-08-20)
#
# The third instance of the pattern that produced sdkguard and bench-check:
# `grep -rn 'gofmt' .github/workflows/ Makefile` returned ZERO hits, so nothing
# had ever checked formatting, and 43 files across 24 packages had drifted by
# 2026-08-20. The sweep that fixed them had to land before this target could,
# or the gate would have been red on 43 pre-existing files from its first run --
# the same trap the --enable-only comment in ci.yml describes for errcheck.
#
# Reports rather than rewriting: a gate that silently edits a contributor's tree
# hides the very drift it is meant to surface. `gofmt -w` is the stated remedy.
#
# web/ is excluded because it holds no Go; the grep also drops any stray vendored
# path. core/web/ and core/examples/*/web/ are excluded for the same reason (npm
# packages ship .go files; 09 §9.4 R1 classification). gofmt walks directories,
# not modules, so `.` already covers core/; the `sort -u` folds the duplicate
# names that listing both GO_MODULE_DIRS entries prints. grep exits 1 when it
# matches nothing, hence the `|| true` -- without it the recipe dies on a CLEAN
# tree under make's -e shell.
fmt-check:
	@echo "🔍 Checking gofmt..."
	@unformatted=$$(gofmt -l $(GO_MODULE_DIRS) | sed 's|^\./||' | sort -u | grep -Ev '^(web|core/web|core/examples/[^/]+/web)/' || true); \
	if [ -n "$$unformatted" ]; then \
		echo "❌ not gofmt-clean:"; \
		echo "$$unformatted"; \
		echo ""; \
		echo "Fix with: gofmt -w <files>"; \
		exit 1; \
	fi
	@echo "✅ gofmt clean"

## tidy-check: `go mod tidy -diff` in every Go module. With `replace => ./core`
## the root go.mod/go.sum must carry what core's packages need, so a PR that
## changes core/go.mod carries the root tidy result too (03 §3.2 item 4).
tidy-check:
	@for d in $(GO_MODULE_DIRS); do \
		echo "🔍 go mod tidy -diff in $$d..."; \
		go -C $$d mod tidy -diff || { echo "❌ $$d: go.mod/go.sum not tidy; run go -C $$d mod tidy"; exit 1; }; \
	done
	@echo "✅ go.mod/go.sum tidy in every module"

## genproto-exclude-root: root mode of the genproto exclude check (03 §3.2
## item 1): no go.mod but core/go.mod carries a genproto exclude, and the root
## workspace probe is green with the exclude and fails without it. The probe
## runs in a throwaway copy under a temp dir, never in this checkout.
genproto-exclude-root:
	@python3 scripts/ci/genproto_exclude_root.py

## module-skew: blocking root-side check that every module supplying a package
## to core's build or tests (`go list -deps -test ./...` in core, linux, darwin
## and windows) resolves to the same version in core and the root, that
## core/go.sum exists (03 §3.2 item 6) and that each pinned module
## (13 §13.5.2) holds its exact version in both. Modules in core's
## `go list -m all` that supply no package are skipped: core CI cannot run
## them, and go mod tidy would delete a require raising them (R1-10 seam). A
## new pin is one more --pin argument, in the PR that makes core require it.
module-skew:
	@python3 scripts/ci/check_module_skew.py --pin github.com/google/jsonschema-go@v0.4.3 --pin go.opentelemetry.io/otel/exporters/prometheus@v0.69.0

## embed-check: every //go:embed input of the root module and of core lies inside
## the Docker build context (.dockerignore, moby semantics) or is an in-image
## output listed in scripts/ci/embed_build_outputs.txt, and that list agrees with
## both Dockerfiles' COPY --from= lines into a go build stage (03 §3.2 item 4).
## go list -e runs over every (GOOS, tag set) of 03 §3.5.1 item 4's list, so a
## tree with no built web/dist passes and no placeholder web/dist is ever made.
## Core's own half is `make -C core embed-check`.
embed-check:
	@python3 scripts/ci/check_embed_context.py

## test-all: Run all tests (backend full + frontend)
test-all: test web-test

## test-all-short: Run all tests with -short backend (prop tests skipped, ~1 min + frontend)
test-all-short: test-short web-test

## test-nightly: Run full suite including slow property tests (nightly CI only)
test-nightly: test web-test coverage-check

## test-frontend: Run frontend tests independently (alias for web-test)
test-frontend: web-test

## test-everything: Every test surface in ONE run, continuing past failures, ending in a matrix
##                  (local pre-PR sweep; replaces the retired scripts/run-all-tests.sh)
.PHONY: fixtures fixtures-check audiobooth-decode
.PHONY: test-everything
test-everything:
	@echo "🧪 Running every test surface: backend, frontend, e2e."
	@echo "   A failing surface does NOT stop the run — the matrix at the end is the verdict."
	@rc_go=0; rc_web=0; rc_e2e=0; \
	echo ""; echo "────── 1/3  backend (go test) ──────"; \
	$(MAKE) --no-print-directory test || rc_go=$$?; \
	echo ""; echo "────── 2/3  frontend (vitest) ──────"; \
	$(MAKE) --no-print-directory web-test || rc_web=$$?; \
	echo ""; echo "────── 3/3  e2e (playwright) ──────"; \
	if command -v lsof >/dev/null 2>&1; then \
	  stale=$$(lsof -ti :8484 2>/dev/null || true); \
	  if [ -n "$$stale" ]; then \
	    echo "⚠️  Killing stale server on :8484 (pids: $$stale)."; \
	    echo "    playwright.config.ts sets reuseExistingServer outside CI, so a leftover"; \
	    echo "    server would make the e2e verdict describe a DIFFERENT build than this one."; \
	    kill -9 $$stale 2>/dev/null || true; \
	  fi; \
	else \
	  echo "ℹ️  lsof unavailable — cannot check for a stale :8484 server."; \
	fi; \
	$(MAKE) --no-print-directory test-e2e || rc_e2e=$$?; \
	echo ""; \
	echo "╭──────────────────────────────────────────╮"; \
	echo "│  test-everything summary                 │"; \
	echo "├──────────────────────────────────────────┤"; \
	[ $$rc_go  -eq 0 ] && echo "│  backend  (go test)      ✅ PASS         │" || echo "│  backend  (go test)      ❌ FAIL (rc=$$rc_go)   │"; \
	[ $$rc_web -eq 0 ] && echo "│  frontend (vitest)       ✅ PASS         │" || echo "│  frontend (vitest)       ❌ FAIL (rc=$$rc_web)   │"; \
	[ $$rc_e2e -eq 0 ] && echo "│  e2e      (playwright)   ✅ PASS         │" || echo "│  e2e      (playwright)   ❌ FAIL (rc=$$rc_e2e)   │"; \
	echo "╰──────────────────────────────────────────╯"; \
	failed=0; \
	for rc in $$rc_go $$rc_web $$rc_e2e; do [ $$rc -eq 0 ] || failed=$$((failed + 1)); done; \
	if [ $$failed -ne 0 ]; then \
	  echo "❌ $$failed of 3 surfaces FAILED."; \
	  exit 1; \
	fi; \
	echo "✅ All 3 surfaces passed."

## test-e2e: Run Playwright E2E tests (chromium + webkit only; excludes demo recording)
test-e2e:
	@echo "🧪 Running E2E tests..."
	@cd $(WEB_DIR) && npm run test:e2e
	@echo "✅ E2E tests passed"

## test-e2e-demo: Run demo recording tests (opt-in; requires live media content)
test-e2e-demo:
	@echo "🎬 Running demo recording tests (chromium-record project)..."
	@cd $(WEB_DIR) && npm run test:e2e:demo
	@echo "✅ Demo recording tests complete"

## manual-smoke: Run all manual smoke scripts against a running server
manual-smoke: smoke-create-books smoke-run-demo

## smoke-create-books: Create test audiobook fixtures on the running server
smoke-create-books:
	@echo "📚 Creating test audiobook fixtures..."
	@bash scripts/create-test-audiobooks.sh

## smoke-run-demo: Run the demo recording script (requires running server with media)
smoke-run-demo:
	@echo "🎬 Running demo recording script..."
	@bash scripts/run_demo_recording.sh

## coverage: Generate coverage report
#
# -timeout 25m on every `go test ./...` here is not decoration. Go's default
# is 10m PER PACKAGE, and internal/server alone takes ~500s on an idle Mac.
#
# That ~500s is a macOS TEMP-FILESYSTEM cost, not the package being slow —
# measured 2026-08-10 on the same commit: 532s with a normal TMPDIR, 33.7s with
# TMPDIR on a RAM disk, and 35.5s on Linux. The Mac used ~61s of CPU across
# 538s of wall clock, i.e. it was blocked on writes, not computing. So a local
# `TMPDIR=/Volumes/<ramdisk> make test` is ~16x faster. The timeout below stays
# regardless: it is the guard for CI and for anyone without a RAM disk.
# Running packages in parallel (which `./...` does) makes them contend, and
# a contended run tips past 600s and dies with "panic: test timed out" —
# naming whichever test happened to be running, which looks like a real
# failure in an unrelated test and sends you debugging the wrong thing.
# Observed 2026-08-09. The other three ./... targets already had it; these
# two did not.
coverage:
	@echo "📊 Generating coverage report..."
	@go test ./... -coverprofile=coverage.out -covermode=atomic -timeout 25m
	@go tool cover -html=coverage.out -o coverage.html
	@echo ""
	@echo "Coverage summary:"
	@go tool cover -func=coverage.out | grep '^total:' | awk '{printf "  Total: %s\n", $$3}'
	@echo ""
	@echo "📄 Detailed report: coverage.html"

## coverage-check: Verify coverage meets 30% threshold (full suite)
coverage-check:
	@echo "🎯 Checking coverage threshold..."
	@go test ./... -coverprofile=coverage.out -covermode=atomic -timeout 25m >/dev/null 2>&1
	@coverage=$$(go tool cover -func=coverage.out | grep '^total:' | awk '{print $$3}' | sed 's/%//'); \
	case "$$coverage" in ''|*[!0-9.]*) echo "❌ could not read total coverage (got '$$coverage'); refusing to pass"; exit 1;; esac; \
	echo "Coverage: $$coverage%"; \
	if [ $$(echo "$$coverage < 30" | bc -l) -eq 1 ]; then \
		echo "❌ Coverage $$coverage% is below 30% threshold"; \
		exit 1; \
	fi; \
	echo "✅ Coverage $$coverage% meets 30% threshold"

## coverage-check-short: Verify coverage using pre-existing coverage.out (produced by test-short).
## Fails if coverage.out is missing or if coverage drops below the committed floor file (.ci/coverage-floor.txt).
## The floor file can only be raised by a human; this ensures we don't silently erode coverage over time.
coverage-check-short:
	@echo "🎯 Checking coverage threshold (-short)..."
	@if [ ! -f coverage.out ]; then \
		echo "❌ coverage.out not found. Run 'make test-short' first."; \
		exit 1; \
	fi
	@echo "Per-package coverage:"
	@go tool cover -func=coverage.out | grep -v '^total:'
	@coverage=$$(go tool cover -func=coverage.out | grep '^total:' | awk '{print $$3}' | sed 's/%//'); \
	case "$$coverage" in ''|*[!0-9.]*) echo "❌ could not read total coverage (got '$$coverage'); refusing to pass"; exit 1;; esac; \
	echo ""; \
	echo "Total coverage: $$coverage%"; \
	floor_file=".ci/coverage-floor.txt"; \
	if [ ! -f "$$floor_file" ]; then \
		echo "❌ $$floor_file not found. Coverage floor file must be committed to the repo."; \
		exit 1; \
	fi; \
	floor=$$(cat $$floor_file); \
	if [ $$(echo "$$coverage < $$floor" | bc -l) -eq 1 ]; then \
		echo "❌ Coverage $$coverage% is below committed floor $$floor%"; \
		exit 1; \
	fi; \
	last_file=".ci/coverage-last.txt"; \
	if [ -f "$$last_file" ]; then \
		last=$$(cat $$last_file); \
		if [ $$(echo "$$coverage < $$last" | bc -l) -eq 1 ]; then \
			echo "⚠️  WARN: Coverage dropped from $$last% to $$coverage%"; \
		fi; \
	fi; \
	mkdir -p .ci; \
	echo "$$coverage" > "$$last_file"; \
	echo "✅ Coverage $$coverage% meets floor $$floor%"

## ci: Fast CI check (short tests — prop tests skipped; use test-nightly for full suite)
ci: mocks-check staticcheck tasklint sdkguard ops-check permissions-check types-check bench-check pprof-check fmt-check tidy-check vet-darwin vet-integration genproto-exclude-root test-schedparity module-skew embed-check test-all-short coverage-check-short lint-errcheck-ratchet lint-deadcode-ratchet
	@echo "✅ All CI checks passed!"

## ci-remote: Same gates as `make ci`, sharded across the CI_NODES runner pool
## (scripts/ci_remote.py; docs/process/ci-remote.md). CI_NODES comes from the
## environment or Makefile.local (never committed). Falls back to `make ci`
## when no node is usable. Extra flags: CI_REMOTE_ARGS="--allow-dirty --quiet".
.PHONY: ci-remote
## ci-woodpecker: Push HEAD and run it through Woodpecker CI on the CI agents; waits for the verdict.
## Offloads make ci from this machine. Needs .claude/.credentials/woodpecker-api.env (see docs/ci/woodpecker.md).
ci-woodpecker:
	@python3 scripts/ci_woodpecker.py $(CI_WOODPECKER_ARGS)

ci-remote:
	@CI_NODES="$(CI_NODES)" python3 scripts/ci_remote.py $(CI_REMOTE_ARGS)

## build-mtls-bridge: Build the mTLS bridge binary (macOS)
build-mtls-bridge:
	@echo "Building mtls-bridge..."
	@go build -ldflags="$(LDFLAGS)" -o mtls-bridge ./cmd/mtls-bridge

## build-mtls-bridge-windows: Cross-compile mTLS bridge for Windows amd64
build-mtls-bridge-windows:
	@echo "Building mtls-bridge.exe for Windows..."
	@GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o mtls-bridge.exe ./cmd/mtls-bridge

## clean: Remove build artifacts
clean:
	@echo "🧹 Cleaning..."
	@rm -f $(BINARY) coverage.out coverage.html
	@echo "✅ Clean complete"

# --- Docker targets ---

## docker: Build Docker image
docker:
	@echo "🐳 Building Docker image..."
	@docker build --build-arg APP_VERSION=$(VERSION) -t audiobook-organizer:latest .
	@echo "✅ Docker image built: audiobook-organizer:latest"

## docker-run: Run with docker compose
docker-run:
	@echo "🐳 Starting with docker compose..."
	@APP_VERSION=$(VERSION) docker compose up -d
	@echo "✅ Running at http://localhost:8484"

## docker-stop: Stop docker compose
docker-stop:
	@docker compose down
	@echo "✅ Stopped"

# --- Release targets ---

## version: Show current version from git tags
version:
	@echo "Version: $(VERSION)"

## release-dry-run: Test GoReleaser config without publishing
release-dry-run: web-build
	@echo "Testing GoReleaser configuration..."
	@goreleaser check
	@goreleaser release --snapshot --clean --skip=publish
	@echo "Dry run complete. Artifacts in dist/"

## release-snapshot: Build snapshot release (no tag required)
release-snapshot: web-build
	@echo "Building snapshot release..."
	@goreleaser release --snapshot --clean
	@echo "Snapshot built. Artifacts in dist/"

## release-headers: Bump file headers changed since the last stable tag (release-only; RELEASE_HEADERS_ARGS="--to HEAD --dry-run" to preview)
.PHONY: release-headers
release-headers:
	@python3 scripts/bump_release_headers.py $(RELEASE_HEADERS_ARGS)

## backup: Create timestamped backup of all prod data directories (requires DEPLOY_HOST)
.PHONY: backup
backup:
	@[ -n "$(DEPLOY_HOST)" ] || (echo "ERROR: DEPLOY_HOST is not set. Add it to Makefile.local or export it."; exit 1)
	@mkdir -p $(BACKUP_DIR)
	@echo "→ Creating backup on $(DEPLOY_HOST)..."
	@STAMP=$$(date +%Y%m%d-%H%M%S); \
		ssh $(DEPLOY_HOST) "tar -czf /tmp/aobackup-$$STAMP.tar.gz \
			-C /var/lib/audiobook-organizer \
			audiobooks.pebble embeddings.db 2>/dev/null || true"; \
		scp $(DEPLOY_HOST):/tmp/aobackup-$$STAMP.tar.gz $(BACKUP_DIR)/; \
		ssh $(DEPLOY_HOST) "rm -f /tmp/aobackup-$$STAMP.tar.gz"; \
		echo "✅ Backup saved to $(BACKUP_DIR)/aobackup-$$STAMP.tar.gz"

## deploy-env-check: Refuse a deploy that cannot be rolled back, or whose deploy/local.conf sets an env name the new binary ignores (reads nothing on the host)
#
# scripts/deploy_env_check.py. `make deploy` and `make deploy-debug` run it
# first (Makefile.local.example), and scripts/deploy-preflight.sh runs it too,
# which a Makefile.local that has not been synced from the example still calls.
#   - retired: deploy/local.conf may not set an env name in
#     deploy/retired-env-names.txt, the list generated from the rename table.
#     A binary that has the flip ignores a `warn` name with one boot warning
#     (the setting silently stops applying) and refuses to boot on a `refuse`
#     one. While the list says `enforced: false` it only reports.
#   - makefile-local: Makefile.local's deploy and deploy-debug must install
#     through install-staged, which keeps the previous binary, unit and
#     local.conf for `make rollback`. DEPLOY_ALLOW_NO_ROLLBACK=1 overrides.
.PHONY: deploy-env-check
deploy-env-check:
	@python3 scripts/deploy_env_check.py --local-conf "$(DEPLOY_LOCAL_CONF)"

## rollback: Swap in the previous deployed binary and restart (requires DEPLOY_HOST, DEPLOY_BIN, DEPLOY_DB; DEPLOY_URL defaults from API_URL or DEPLOY_HOST)
#
# scripts/deploy_rollback.py rollback runs it; the decisions are the store
# guard's (scripts/storage_format_guard.py; 05-storage §5S.3.7 "The
# binary-swap guard"). Before anything is swapped it
#   - reads the rollback helpers' config on the host and refuses unless it
#     names DEPLOY_BIN, DEPLOY_DB and DEPLOY_UNIT;
#   - refuses while a restore or reset swap is in flight (the in-flight
#     probe, shared with rollback-restore, no override); a pending intent
#     passes, because the older build rejects it;
#   - compares the store's levels (DEPLOY_DB.storage-levels) with what
#     DEPLOY_BIN.prev serves (--print-storage-levels; an R0 binary falls back
#     to --print-storage-format) and refuses when any owner's store level is
#     above .prev's, naming `make rollback-restore`. Only a store no core
#     build opened (no levels file and no checkpoint pointer) keeps HEAD's
#     projection rule; ROLLBACK_IGNORE_FORMAT=1 only covers an unreadable
#     projection sidecar, never levels and never the probe.
# Then it matches the unit type to .prev, reads the unit's InvocationID,
# installs .prev atomically and restarts. The wait refuses "ready" until the
# unit has a new InvocationID: a restart that never ran leaves the old
# process ready on /health. A restart sudo refuses fails at once.
# The previous release's service environment goes back with its binary: every
# deploy that replaces a binary keeps the unit and the local.conf drop-in that
# binary ran under, as one generation named by the binary's sha256
# (DEPLOY_BIN.envgen/), and the swap installs the generation of the binary it
# puts back (install-staged rollback; daemon-reload), found by that hash and
# never by position. It is checked before anything is stopped, and a rollback
# with no kept environment for the binary (a .prev that was not installed
# through the helpers, or a release built elsewhere, whose hash no deploy has
# seen) refuses rather than start the old build under the new environment.
# ROLLBACK_ENV=<sha256> names the generation to use when the hash differs; the
# recipe refuses when that generation's recorded store levels differ from
# .prev's. `make rollback-check` lists the generations (read-only).
# Privileged steps go through the root-owned rollback helpers, each granted
# in the deploy user's sudoers drop-in (docs/system/deploy-and-gpu-ops.md).
.PHONY: rollback
rollback:
	@[ -n "$(DEPLOY_HOST)" ] || (echo "ERROR: DEPLOY_HOST is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_BIN)" ] || (echo "ERROR: DEPLOY_BIN is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_DB)" ] || (echo "ERROR: DEPLOY_DB is not set. Set it to the main Pebble store path on DEPLOY_HOST (the --db / DATABASE_PATH value) in Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_URL)" ] || (echo "ERROR: DEPLOY_URL is empty. Set DEPLOY_URL (or API_URL, or DEPLOY_HOST) in Makefile.local or export it."; exit 1)
	@ROLLBACK_IGNORE_FORMAT="$(ROLLBACK_IGNORE_FORMAT)" python3 scripts/deploy_rollback.py rollback \
	  --guard="$(ROLLBACK_GUARD)" --host="$(DEPLOY_HOST)" --bin="$(DEPLOY_BIN)" --db="$(DEPLOY_DB)" \
	  --url="$(DEPLOY_URL)" --unit="$(DEPLOY_UNIT)" --timeout="$(DEPLOY_READY_TIMEOUT)" \
	  --env="$(ROLLBACK_ENV)"

## rollback-restore: Restore the pre-upgrade checkpoint (or ROLLBACK_ARCHIVE=<file name in the helpers' archive_dir>) with the current binary, then reinstall .prev and start; RELEASE=<tag> first fetches that release as .prev (requires DEPLOY_HOST, DEPLOY_BIN, DEPLOY_DB; DEPLOY_URL as for rollback)
#
# The rollback of a release whose boot ran a level step (R2), where a binary
# swap is refused (05-storage §5S.3.12 row `make rollback-restore`, 09 §9.2.1
# "Rollback"). scripts/deploy_rollback.py restore runs it:
#   1. Read-only checks while the service still runs, so a refusal leaves it
#      running: the helpers' config, DEPLOY_BIN.prev exists, the in-flight
#      probe, the source (the latest restorable checkpoint's from_vector, or
#      the levels of the archived store, read from a scratch copy the helper
#      extracts and deletes as the service user), and DEPLOY_BIN.prev
#      --print-storage-levels, which must EQUAL the source's levels.
#      RELEASE=<tag> (the release the checkpoint was taken under, e.g. the
#      pre-freeze tag after an R2 hotfix) replaces the .prev check: once the
#      source is read, the CURRENT binary's `updater fetch-release --version
#      <tag>` downloads that release to the helpers' stage_bin, as the deploy
#      user; its levels must EQUAL the source's; only then does the
#      install-staged helper install it as DEPLOY_BIN.prev (replacing any
#      .prev). A refusal before that deletes the fetched file and leaves
#      .prev as it was. The fetch is 05-updater §5U.4.
#   2. Match the unit type to .prev and read the InvocationID, still before
#      the stop.
#   3. Stop the unit; check it stays stopped; probe again.
#   4. The CURRENT binary's storage restore-offline --accept-loss through the
#      restore-offline helper: as the service user, in a transient unit that
#      outlives a dropped connection. Its swap lock refuses while a service
#      is running or starting; nothing retries it.
#   5. Check the unit stayed stopped; install .prev atomically; start; wait
#      as rollback does.
# The kept unit and local.conf are restored with .prev in step 5, like
# rollback (the generation of the release's own hash, or ROLLBACK_ENV=<sha256>
# when RELEASE= fetched a build that was never deployed from here), and the
# environment is checked for the fetched file BEFORE it replaces .prev, so a
# refusal leaves .prev and its environment as they were. Every
# failure after a change says what state the host is in and prints the
# commands that finish or undo the rollback. The unit is not masked
# (systemctl mask refuses a unit file installed in /etc/systemd/system).
.PHONY: rollback-restore
rollback-restore:
	@[ -n "$(DEPLOY_HOST)" ] || (echo "ERROR: DEPLOY_HOST is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_BIN)" ] || (echo "ERROR: DEPLOY_BIN is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_DB)" ] || (echo "ERROR: DEPLOY_DB is not set. Set it to the main Pebble store path on DEPLOY_HOST (the --db / DATABASE_PATH value) in Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_URL)" ] || (echo "ERROR: DEPLOY_URL is empty. Set DEPLOY_URL (or API_URL, or DEPLOY_HOST) in Makefile.local or export it."; exit 1)
	@python3 scripts/deploy_rollback.py restore \
	  --guard="$(ROLLBACK_GUARD)" --host="$(DEPLOY_HOST)" --bin="$(DEPLOY_BIN)" --db="$(DEPLOY_DB)" \
	  --url="$(DEPLOY_URL)" --unit="$(DEPLOY_UNIT)" --timeout="$(DEPLOY_READY_TIMEOUT)" \
	  --archive="$(ROLLBACK_ARCHIVE)" --release="$(RELEASE)" --env="$(ROLLBACK_ENV)"

## deploy-release: Deploy a TAGGED release (RELEASE=<tag>, e.g. an R2 release candidate) fetched on the host, with no local build (requires DEPLOY_HOST, DEPLOY_BIN, DEPLOY_DB, RELEASE; DEPLOY_URL defaults from API_URL or DEPLOY_HOST)
#
# scripts/deploy_rollback.py deploy runs it (R2-01t; the steps are in its
# docstring). The CURRENT binary's `updater fetch-release` downloads the tag to
# the helpers' stage_bin as the deploy user; the file's own --version-json must
# name the tag; then the root-owned helpers install the unit and the binary
# exactly as `make deploy` does, the replaced binary becoming <bin>.prev with the
# unit and local.conf it ran under, so `make rollback` puts them back together.
# The sha256 handed to install-staged is measured on the host, never taken from
# a local file. Like `make deploy`, it first runs deploy-env-check (no retired
# env name in deploy/local.conf; a Makefile.local deploy that keeps a rollback
# state), then uploads deploy/local.conf, when there is one, to the helpers'
# stage_local_conf and has install-staged render it, so the env renames a release
# needs reach the host. DEPLOY_LOCAL_CONF names another file; none present means
# the host's local.conf stays as it is.
# Set DEPLOY_READY_TIMEOUT to the measured first-boot time for a release that
# migrates the store (the wait refuses ready until the unit has a new
# InvocationID, and passes exit 78, the binary refusing the store or a
# configuration source, through).
.PHONY: deploy-release
deploy-release: deploy-env-check
	@[ -n "$(RELEASE)" ] || (echo "ERROR: RELEASE is not set. Pass the release tag: make deploy-release RELEASE=<tag>"; exit 1)
	@[ -n "$(DEPLOY_HOST)" ] || (echo "ERROR: DEPLOY_HOST is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_BIN)" ] || (echo "ERROR: DEPLOY_BIN is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_DB)" ] || (echo "ERROR: DEPLOY_DB is not set. Set it to the main Pebble store path on DEPLOY_HOST (the --db / DATABASE_PATH value) in Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_URL)" ] || (echo "ERROR: DEPLOY_URL is empty. Set DEPLOY_URL (or API_URL, or DEPLOY_HOST) in Makefile.local or export it."; exit 1)
	@python3 scripts/deploy_rollback.py deploy \
	  --guard="$(ROLLBACK_GUARD)" --host="$(DEPLOY_HOST)" --bin="$(DEPLOY_BIN)" --db="$(DEPLOY_DB)" \
	  --url="$(DEPLOY_URL)" --unit="$(DEPLOY_UNIT)" --timeout="$(DEPLOY_READY_TIMEOUT)" \
	  --release="$(RELEASE)" --local-conf="$(wildcard $(DEPLOY_LOCAL_CONF))"

## rollback-check: List the environment generations the deploy host keeps for rollback, and which one .prev matches (read-only; requires DEPLOY_HOST, DEPLOY_BIN, DEPLOY_DB)
#
# Runs `install-staged rollback list` over ssh: sha256, the version and store
# levels the deploy recorded, whether it is pinned, and what the files hold
# (never their content). Nothing is stopped, fetched or changed.
.PHONY: rollback-check
rollback-check:
	@[ -n "$(DEPLOY_HOST)" ] || (echo "ERROR: DEPLOY_HOST is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_BIN)" ] || (echo "ERROR: DEPLOY_BIN is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_DB)" ] || (echo "ERROR: DEPLOY_DB is not set. Set it to the main Pebble store path on DEPLOY_HOST (the --db / DATABASE_PATH value) in Makefile.local or export it."; exit 1)
	@python3 scripts/deploy_rollback.py check \
	  --guard="$(ROLLBACK_GUARD)" --host="$(DEPLOY_HOST)" --bin="$(DEPLOY_BIN)" --db="$(DEPLOY_DB)" \
	  --unit="$(DEPLOY_UNIT)"

## export-keyring: Run `secrets export-keyring` as the service user on DEPLOY_HOST (through a root-owned rollback helper, no raw sudo) and copy the file into OFFHOST_DIR on this machine (R2 runbook Step 7; requires DEPLOY_HOST, DEPLOY_BIN, DEPLOY_DB)
#
# The service may be running: `secrets export-keyring` opens no store and takes
# no lock. The helper leaves the file in export_dir (rollback.conf), mode 0600,
# owned by the deploy user; scripts/export_offhost.py copies it with scp into
# $(OFFHOST_DIR) (default ~/aorg-offhost/<UTC stamp>, mode 0700), checks its size
# and sha256, then deletes the remote copy. The file holds secrets: keep it with
# the install's archive, off shared storage. Needs the helper bundle installed
# with export_dir set (docs/system/deploy-and-gpu-ops.md, Rollback helpers).
OFFHOST_DIR ?=
export-keyring: export AORG_OH_WHAT = keyring
export-keyring: export AORG_OH_HOST = $(DEPLOY_HOST)
export-keyring: export AORG_OH_BIN = $(DEPLOY_BIN)
export-keyring: export AORG_OH_DB = $(DEPLOY_DB)
export-keyring: export AORG_OH_UNIT = $(DEPLOY_UNIT)
export-keyring: export AORG_OH_GUARD = $(ROLLBACK_GUARD)
export-keyring: export AORG_OH_DIR = $(OFFHOST_DIR)
.PHONY: export-keyring
export-keyring:
	@[ -n "$$AORG_OH_HOST" ] || (echo "ERROR: DEPLOY_HOST is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$$AORG_OH_BIN" ] || (echo "ERROR: DEPLOY_BIN is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$$AORG_OH_DB" ] || (echo "ERROR: DEPLOY_DB is not set. Set it to the main Pebble store path on DEPLOY_HOST (the --db / DATABASE_PATH value) in Makefile.local or export it."; exit 1)
	@python3 scripts/export_offhost.py

## export-install-secrets: Copy the install's .encryption_key and config.yaml off DEPLOY_HOST into OFFHOST_DIR (through a root-owned rollback helper, no raw sudo; R2 runbook Step 1; requires DEPLOY_HOST, DEPLOY_BIN, DEPLOY_DB)
#
# Same shape and files-on-disk rules as export-keyring. Where the files are is
# read from the helper's rollback.conf, not guessed here: .encryption_key in
# state_dir (else beside the store), config.yaml beside the store. A config.yaml
# that does not exist is reported as absent, not an error.
export-install-secrets: export AORG_OH_WHAT = install-secrets
export-install-secrets: export AORG_OH_HOST = $(DEPLOY_HOST)
export-install-secrets: export AORG_OH_BIN = $(DEPLOY_BIN)
export-install-secrets: export AORG_OH_DB = $(DEPLOY_DB)
export-install-secrets: export AORG_OH_UNIT = $(DEPLOY_UNIT)
export-install-secrets: export AORG_OH_GUARD = $(ROLLBACK_GUARD)
export-install-secrets: export AORG_OH_DIR = $(OFFHOST_DIR)
.PHONY: export-install-secrets
export-install-secrets:
	@[ -n "$$AORG_OH_HOST" ] || (echo "ERROR: DEPLOY_HOST is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$$AORG_OH_BIN" ] || (echo "ERROR: DEPLOY_BIN is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$$AORG_OH_DB" ] || (echo "ERROR: DEPLOY_DB is not set. Set it to the main Pebble store path on DEPLOY_HOST (the --db / DATABASE_PATH value) in Makefile.local or export it."; exit 1)
	@python3 scripts/export_offhost.py

## service-stop: Stop ONLY the service on DEPLOY_HOST and wait until it is inactive (no raw sudo; R2 runbook Step 0; requires DEPLOY_HOST; DRY_RUN=1 looks and changes nothing)
## service-start: Start ONLY the service on DEPLOY_HOST and wait until it is active (same sudoers lines, no new one; DRY_RUN=1 looks and changes nothing)
#
# The deploy user's sudoers drop-in already grants `systemctl stop|start <unit>`
# for exactly DEPLOY_UNIT. scripts/service_control_offhost.py checks the state
# first (already there: nothing to do), runs that one command, then waits until
# the unit is `inactive` (stop) or `active` (start; `failed` ends the wait). The
# owner's equivalents on the server are deploy/owner/service-stop.sh and
# service-start.sh.
DRY_RUN ?=
service-stop service-start: export AORG_OH_HOST = $(DEPLOY_HOST)
service-stop service-start: export AORG_OH_UNIT = $(DEPLOY_UNIT)
service-stop service-start: export AORG_OH_GUARD = $(ROLLBACK_GUARD)
service-stop service-start: export AORG_OH_DRY = $(DRY_RUN)
service-stop: export AORG_OH_WHAT = stop
service-start: export AORG_OH_WHAT = start
.PHONY: service-stop service-start
service-stop service-start:
	@[ -n "$$AORG_OH_HOST" ] || (echo "ERROR: DEPLOY_HOST is not set. Add it to Makefile.local or export it."; exit 1)
	@python3 scripts/service_control_offhost.py

## cutover-blockers-list: List the rows that block the cutover on DEPLOY_HOST (a root-owned rollback helper, no raw sudo; the service must already be stopped) and copy the list and the rows file into OFFHOST_DIR on this machine (R2 runbook Step 0, Path B; requires DEPLOY_HOST, DEPLOY_BIN, DEPLOY_DB)
#
# The helper refuses unless the service unit is inactive; it never stops or
# starts it. It runs `storage cutover-blockers list --out <scratch>` as the
# service user and leaves two files in export_dir (mode 0600, the deploy user's):
# aorg-cutover-blockers-<stamp>.txt (keys, steps, reasons: no values) and, when
# something blocks, .json (the rows WITH their values, which can be credential
# hashes). scripts/cutover_blockers_offhost.py copies them into $(OFFHOST_DIR)
# (default ~/aorg-offhost/<UTC stamp>, mode 0700), checks size and sha256,
# deletes the remote copies and prints the list. The owner's equivalent on the
# server is deploy/owner/cutover-blockers-list.sh.
cutover-blockers-list: export AORG_OH_WHAT = list
cutover-blockers-list: export AORG_OH_HOST = $(DEPLOY_HOST)
cutover-blockers-list: export AORG_OH_BIN = $(DEPLOY_BIN)
cutover-blockers-list: export AORG_OH_DB = $(DEPLOY_DB)
cutover-blockers-list: export AORG_OH_UNIT = $(DEPLOY_UNIT)
cutover-blockers-list: export AORG_OH_GUARD = $(ROLLBACK_GUARD)
cutover-blockers-list: export AORG_OH_DIR = $(OFFHOST_DIR)
.PHONY: cutover-blockers-list
cutover-blockers-list:
	@[ -n "$$AORG_OH_HOST" ] || (echo "ERROR: DEPLOY_HOST is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$$AORG_OH_BIN" ] || (echo "ERROR: DEPLOY_BIN is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$$AORG_OH_DB" ] || (echo "ERROR: DEPLOY_DB is not set. Set it to the main Pebble store path on DEPLOY_HOST (the --db / DATABASE_PATH value) in Makefile.local or export it."; exit 1)
	@python3 scripts/cutover_blockers_offhost.py

## cutover-blockers-apply: Apply ONE fix or delete from a local request file (REQUEST=<file>) to the store on DEPLOY_HOST through a root-owned rollback helper (no raw sudo; the service must already be stopped; R2 runbook Step 0, Path B; requires DEPLOY_HOST, DEPLOY_BIN, DEPLOY_DB, REQUEST)
#
# REQUEST is a JSON file of yours (mode 0600): {"action":"fix","key":"<lowercase
# hex>","value":"<base64>"} or {"action":"delete","key":"<lowercase hex>"}.
# scripts/cutover_blockers_offhost.py checks it with the helper's own parser,
# refuses if the host already holds a request, copies it to export_dir under the
# fixed name, sets mode 0600 and checks size and sha256 there, runs the helper
# (no arguments), copies the result file back and prints it. The helper deletes
# the request after a success. A `delete` has no tracked undo before the R2
# cutover: the restore point is a web-app backup taken before Step 0 and copied
# off the host (`make rollback-restore ROLLBACK_ARCHIVE=<it>` restores the data
# but also installs .prev). A refusal before the helper started anything prints
# NOT-RUN and exits 4; this recipe then removes the request it sent. The owner's
# equivalent on the server is deploy/owner/cutover-blockers-apply.sh.
REQUEST ?=
cutover-blockers-apply: export AORG_OH_WHAT = apply
cutover-blockers-apply: export AORG_OH_HOST = $(DEPLOY_HOST)
cutover-blockers-apply: export AORG_OH_BIN = $(DEPLOY_BIN)
cutover-blockers-apply: export AORG_OH_DB = $(DEPLOY_DB)
cutover-blockers-apply: export AORG_OH_UNIT = $(DEPLOY_UNIT)
cutover-blockers-apply: export AORG_OH_GUARD = $(ROLLBACK_GUARD)
cutover-blockers-apply: export AORG_OH_DIR = $(OFFHOST_DIR)
cutover-blockers-apply: export AORG_OH_REQUEST = $(REQUEST)
.PHONY: cutover-blockers-apply
cutover-blockers-apply:
	@[ -n "$$AORG_OH_HOST" ] || (echo "ERROR: DEPLOY_HOST is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$$AORG_OH_BIN" ] || (echo "ERROR: DEPLOY_BIN is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$$AORG_OH_DB" ] || (echo "ERROR: DEPLOY_DB is not set. Set it to the main Pebble store path on DEPLOY_HOST (the --db / DATABASE_PATH value) in Makefile.local or export it."; exit 1)
	@[ -n "$$AORG_OH_REQUEST" ] || (echo "ERROR: REQUEST is not set. Pass REQUEST=<your request file> (see the comment above this target)."; exit 1)
	@python3 scripts/cutover_blockers_offhost.py

## install-rollback-helpers: The owner's one-time install of the rollback helper bundle ON THE DEPLOY HOST: dry run by default, APPLY=1 installs (needs DEPLOY_BIN, DEPLOY_DB; see ROLLBACK_INSTALL_ARGS)
#
# Run it on the deploy host, in a checkout of the commit being deployed. It
# installs the bundle, rollback.conf and the sudoers drop-in (rendered from the
# recipes' own command table, checked with `visudo -c` on a temporary file
# before it is moved into place), and shows what it would do first. Idempotent.
# ROLLBACK_INSTALL_ARGS carries the host's own values, for example:
#   ROLLBACK_INSTALL_ARGS="--deploy-user alfred --service-user audiobook \
#     --state-dir /var/lib/audiobook-organizer --archive-dir /var/backups/ao \
#     --stage-bin /home/alfred/audiobook-organizer \
#     --stage-local-conf /home/alfred/audiobook-organizer-local.conf"
# Install the bundle FIRST, then sync Makefile.local from Makefile.local.example:
# the synced recipes call the helper at their first step.
# APPLY=1 does not run the installer from this checkout: it runs as root and
# loads scripts/storage_format_guard.py, which the deploy user can edit here.
# The recipe exports HEAD (the dry run shows the working tree; what is installed
# is HEAD) into a fresh root-made `mktemp -d` under $(ROLLBACK_EXPORT_DIR)
# (default /opt), runs the installer from it, and removes it on the way out
# (a pre-created directory or a file an earlier run left cannot be picked up).
ROLLBACK_EXPORT_DIR ?= /opt
.PHONY: install-rollback-helpers
install-rollback-helpers:
	@[ -n "$(DEPLOY_BIN)" ] || (echo "ERROR: DEPLOY_BIN is not set. Add it to Makefile.local or export it."; exit 1)
	@[ -n "$(DEPLOY_DB)" ] || (echo "ERROR: DEPLOY_DB is not set. Set it to the main Pebble store path on this host in Makefile.local or export it."; exit 1)
	@if [ -n "$(APPLY)" ]; then \
	  set -e; \
	  echo "→ Exporting HEAD to a fresh root-owned directory under $(ROLLBACK_EXPORT_DIR) (the installer runs as root and will not run from a checkout that is not root's)..."; \
	  git archive HEAD deploy/rollback-helpers deploy/audiobook-organizer.service scripts/storage_format_guard.py > /dev/null; \
	  exp=$$(sudo mktemp -d "$(ROLLBACK_EXPORT_DIR)/aorg-install.XXXXXX"); \
	  case "$$exp" in "$(ROLLBACK_EXPORT_DIR)"/aorg-install.??????) ;; *) echo "ERROR: unexpected export directory '$$exp'"; exit 1;; esac; \
	  trap 'sudo rm -rf -- "$$exp"' EXIT; \
	  git -c tar.umask=0022 archive HEAD deploy/rollback-helpers deploy/audiobook-organizer.service scripts/storage_format_guard.py | sudo tar -x -f - --no-same-owner -C "$$exp"; \
	  sudo python3 -I -B "$$exp/deploy/rollback-helpers/install_helpers.py" \
	    --bin="$(DEPLOY_BIN)" --db="$(DEPLOY_DB)" --unit="$(DEPLOY_UNIT)" $(ROLLBACK_INSTALL_ARGS) \
	    --apply $(if $(REPLACE_CONF),--replace-conf,); \
	else \
	  python3 -I -B deploy/rollback-helpers/install_helpers.py --bin="$(DEPLOY_BIN)" --db="$(DEPLOY_DB)" \
	    --unit="$(DEPLOY_UNIT)" $(ROLLBACK_INSTALL_ARGS) $(if $(REPLACE_CONF),--replace-conf,); \
	fi

## install-host-conf: The owner's install of the unit's host.conf drop-in ON THE DEPLOY HOST from HOST_CONF (default deploy/host.conf, gitignored): dry run by default, APPLY=1 installs and daemon-reloads, never restarts
#
# Run it on the deploy host, in a checkout of the commit being deployed, AFTER
# `make install-rollback-helpers` (it takes the service user, group and unit
# from the rollback.conf that wrote). host.conf is the file the helpers'
# install-staged refuses to work without; deploy/host.conf.example is the
# template. The dry run runs the file through the helper's own rule check, shows
# create / replace / fix / unchanged and the diff against what is installed, and
# changes nothing. APPLY=1 exports HEAD to a fresh root-made `mktemp -d` under
# $(ROLLBACK_EXPORT_DIR), exactly as install-rollback-helpers does, runs the
# installer from it with sudo, installs root:root 0644 atomically, runs
# `systemctl daemon-reload` and prints the unit's DropInPaths. It does NOT
# restart the service and grants the deploy user nothing (no sudoers line): it
# runs under your own sudo. HOST_CONF is read once, by the root installer, which
# refuses a symlink in any component, a non-regular file, a file with a second
# link or one that is not owned by the user who ran sudo.
HOST_CONF ?= deploy/host.conf
# The values reach the recipe as environment variables, never as text spliced
# into the shell line: a quote, space or `;` in HOST_CONF, DEPLOY_UNIT, APPLY or
# ROLLBACK_EXPORT_DIR cannot add an argument (--systemctl, say) to a command that
# runs under sudo. The installer also refuses a unit name that is not a unit name
# and takes --systemctl only with --root (its tests).
install-host-conf: export AORG_HC_SOURCE = $(HOST_CONF)
install-host-conf: export AORG_HC_UNIT = $(DEPLOY_UNIT)
install-host-conf: export AORG_HC_EXPORT = $(ROLLBACK_EXPORT_DIR)
install-host-conf: export AORG_HC_APPLY = $(APPLY)
.PHONY: install-host-conf
install-host-conf:
	@[ -e "$$AORG_HC_SOURCE" ] || [ -L "$$AORG_HC_SOURCE" ] || (echo "ERROR: $$AORG_HC_SOURCE does not exist. Copy deploy/host.conf.example to deploy/host.conf, fill in this host's values, and run again (or give HOST_CONF=<path>)."; exit 1)
	@hc="$$AORG_HC_SOURCE"; case "$$hc" in /*) ;; *) hc="$$PWD/$$hc";; esac; \
	if [ -n "$$AORG_HC_APPLY" ]; then \
	  set -e; \
	  echo "→ Exporting HEAD to a fresh root-owned directory under $$AORG_HC_EXPORT (the installer runs as root and will not run from a checkout that is not root's)..."; \
	  git archive HEAD deploy/rollback-helpers > /dev/null; \
	  exp=$$(sudo mktemp -d "$$AORG_HC_EXPORT/aorg-install.XXXXXX"); \
	  case "$$exp" in "$$AORG_HC_EXPORT"/aorg-install.??????) ;; *) echo "ERROR: unexpected export directory '$$exp'"; exit 1;; esac; \
	  trap 'sudo rm -rf -- "$$exp"' EXIT; \
	  git -c tar.umask=0022 archive HEAD deploy/rollback-helpers | sudo tar -x -f - --no-same-owner -C "$$exp"; \
	  sudo python3 -I -B "$$exp/deploy/rollback-helpers/install_helpers.py" \
	    --host-conf="$$hc" --unit="$$AORG_HC_UNIT" --apply; \
	else \
	  python3 -I -B deploy/rollback-helpers/install_helpers.py \
	    --host-conf="$$hc" --unit="$$AORG_HC_UNIT"; \
	fi

# Quick aliases
.PHONY: t c b v
t: test
c: coverage
b: build
v: version

# Wave 0 of the silent-failure sweep. See .golangci.yml for why this enables
# exactly one linter, and docs/audits/2026-08-11-silent-failure-error-discards.md
# for the population it measures. Deliberately NOT wired into `make ci`: 922
# findings is a backlog to burn down over waves 4-13, not a gate to fail on today.
#
# 2026-08-18: .golangci.yml now also carries interfacebloat + nolintlint (the
# interface-width gate). Both targets below therefore pass --enable-only, which
# OVERRIDES the config's enable list. Without it a bare `golangci-lint run`
# reports errcheck+interfacebloat together and the attributability this file's
# header exists to protect is gone. Do not drop the selector.
.PHONY: lint-errcheck lint-errcheck-full lint-width lint-width-full
lint-errcheck: ## Run the Wave 0 errcheck config (exclusions applied)
	golangci-lint run --enable-only errcheck ./...

lint-errcheck-full: ## Same, with a count — use this to verify a new exclusion actually matched
	@golangci-lint run --enable-only errcheck ./... 2>&1 | tail -3

lint-errcheck-ratchet: ## Ratchet gate: fails if errcheck findings went up (or down without lowering .errcheck-baseline)
	@bash scripts/check-errcheck-ratchet.sh

## deadcode-install: Build the pinned deadcode (x/tools v0.51.0) into GOBIN from
## tools/deadcode/go.mod. go.sum-verified, so it builds offline from a warm
## module cache, like staticcheck-install and mockery-install.
DEADCODE := $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)/deadcode

deadcode-install:
	@go -C tools/deadcode install tool

lint-deadcode-ratchet: deadcode-install ## Ratchet gate: fails if a NEW production function becomes unreachable from every main (deadcode)
	@DEADCODE_BIN="$${DEADCODE_BIN:-$(DEADCODE)}" python3 scripts/deadcode-ratchet.py

lint-width: ## Interface-width gate (interfacebloat + nolintlint), same selector CI uses
	golangci-lint run --enable-only interfacebloat,nolintlint ./...

lint-width-full: ## Same, with a count — compare against .github/interface-width-baseline.json
	@golangci-lint run --enable-only interfacebloat,nolintlint ./... 2>&1 | tail -3
