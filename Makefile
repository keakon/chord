# Common developer shortcuts.
#
# This Makefile is intentionally minimal: it mirrors the commands used in CI and
# CONTRIBUTING.md without adding extra tooling assumptions.

SHELL := /bin/bash

GO ?= go
PKGS ?= ./...
# Extra go test flags for `make test` / `make test-fast`, for example
# GO_TESTFLAGS="-run 'Compaction|Memory' -v". The preflight gate clears it.
GO_TESTFLAGS ?=
LOCAL ?= github.com/keakon/chord
# --default-temp lets the runner use os.TempDir(): on Unix an explicit TMPDIR
# selects the parent base, on Windows native TMP/TEMP pass through, and
# scripts/test_tmpdir.sh is never invoked.
RUN_GO = CHORD_GO='$(GO)' bash scripts/run_tests.sh --default-temp

GOIMPORTS ?= goimports
STATICCHECK ?= staticcheck
VULNCHECK_VERSION ?= v1.11.0
GOPLS_VERSION ?= v0.24.0
# gopls runs on the host even when GOOS/GOARCH select another analysis target,
# and the versioned directory keeps an older pin from being reused.
GOPLS_DIR := $(shell $(GO) env GOCACHE)/chord-gopls/$(GOPLS_VERSION)-$(shell $(GO) env GOHOSTOS)-$(shell $(GO) env GOHOSTARCH)
GOPLS ?= $(GOPLS_DIR)/gopls
MODERNIZE_VERSION ?= v0.50.0
MODERNIZE ?= $(GO) run golang.org/x/tools/go/analysis/passes/modernize/cmd/modernize@$(MODERNIZE_VERSION)

.PHONY: ci preflight build build-fast fmt fmt-check deps-check vuln-check test test-fast test-cover stress race race-fast vet staticcheck gopls-install gopls-check modernize-check deadcode-check docs-check docs-examples-check resource-scripts-check model-catalog-check bench-tui clean

ci: fmt-check deps-check vuln-check test-cover stress race vet staticcheck gopls-check modernize-check deadcode-check docs-check docs-examples-check resource-scripts-check

# Same Go gates as .githooks/pre-push; docs and script self-tests stay in the
# hook because they depend on the changed paths. deadcode-check covers the host
# target only; the other baselines stay in the CI deadcode job.
#
# The test run is the longest gate and mostly waits on a few packages, so the
# static analysis gates run beside it instead of before it. The tests run the
# test-fast command without GO_TESTFLAGS: local test flags must not narrow the
# gate's test run.
PREFLIGHT_STATIC = $(MAKE) --no-print-directory vet staticcheck gopls-check modernize-check deadcode-check
preflight: fmt-check deps-check
	@./scripts/run_beside.sh 'static analysis' '$(PREFLIGHT_STATIC)' -- \
		env CHORD_GO='$(GO)' bash scripts/run_tests.sh $(GO) test $(PKGS)

# Release-style build: pure Go (no cgo), path-trimmed, and stripped.
build:
	CGO_ENABLED=0 $(RUN_GO) $(GO) build -trimpath -ldflags "-s -w" -o chord ./cmd/chord/

# Kept as a separate entry point, but it deliberately uses the same default
# managed build route as `build`; only `test-fast` auto-selects the measured
# memory temp.
build-fast: build

# fmt / fmt-check cover every Go file Git tracks or would add. Ignored private
# trees (for example .chord/) must never block the gate or get rewritten by it.
fmt:
	./scripts/goimports_files.sh $(GOIMPORTS) -w -local $(LOCAL)

fmt-check:
	@out="$$( ./scripts/goimports_files.sh $(GOIMPORTS) -l -local $(LOCAL) )" || exit $$?; \
	if [[ -n "$$out" ]]; then \
		echo "goimports formatting needed:"; \
		echo "$$out"; \
		echo "Run: make fmt"; \
		exit 1; \
	fi

deps-check:
	./scripts/check_deps.sh

# Reachable vulnerability scan. Kept out of preflight: it downloads the
# vulnerability database and can be slow, so CI owns it and `make ci` reproduces it.
vuln-check:
	$(GO) run golang.org/x/vuln/cmd/govulncheck@$(VULNCHECK_VERSION) ./...

test:
	@CHORD_GO='$(GO)' bash scripts/run_tests.sh --default-temp $(GO) test -count=1 $(value GO_TESTFLAGS) $(PKGS)

# Opt-in speed-up: run the tests with a memory-backed temp dir when one is
# available, otherwise fall back to the default temp dir. See
# scripts/test_tmpdir.sh and CONTRIBUTING.md. Unix runs share a per-boot work
# root so go test result caching skips unchanged packages; `make test` keeps
# -count=1 for a fresh full run.
test-fast:
	@CHORD_GO='$(GO)' bash scripts/run_tests.sh $(GO) test $(value GO_TESTFLAGS) $(PKGS)

test-cover:
	CHORD_GO='$(GO)' CHORD_TEST_COUNT=1 ./scripts/check_ci_local.sh $(PKGS)

stress:
	CHORD_GO='$(GO)' ./scripts/check_ci_stress.sh

race:
	CHORD_GO='$(GO)' ./scripts/check_ci_race.sh $(PKGS)

# Local race gate: same script and checks as CI through the managed cache
# runner. It does not invoke the automatic RAM temp resolver; only `test-fast`
# auto-selects the measured memory-backed temp directory.
race-fast:
	@CHORD_GO='$(GO)' bash scripts/run_tests.sh --default-temp ./scripts/check_ci_race.sh $(PKGS)

vet:
	$(RUN_GO) $(GO) vet $(PKGS)

staticcheck:
	$(RUN_GO) $(STATICCHECK) -checks 'all,-ST1000' $(PKGS)

# Keep cache paths in shell quotes so Make does not split paths with spaces.
gopls-install:
	@if [[ ! -x '$(GOPLS_DIR)/gopls' ]]; then \
		mkdir -p '$(GOPLS_DIR)' && \
		GOOS=$(shell $(GO) env GOHOSTOS) GOARCH=$(shell $(GO) env GOHOSTARCH) GOBIN='$(GOPLS_DIR)' $(RUN_GO) $(GO) install golang.org/x/tools/gopls@$(GOPLS_VERSION); \
	fi

ifeq ($(GOPLS),$(GOPLS_DIR)/gopls)
GOPLS_DEP := gopls-install
endif

gopls-check: $(GOPLS_DEP)
	GOPLS='$(GOPLS)' $(RUN_GO) ./scripts/check_gopls.sh $(PKGS)

modernize-check:
	$(RUN_GO) $(MODERNIZE) -test $(PKGS)

deadcode-check:
	$(RUN_GO) ./scripts/check_deadcode.sh

docs-check:
	./scripts/check_docs_consistency.sh

docs-examples-check:
	./scripts/check_docs_examples.sh

resource-scripts-check:
	bash -n scripts/test_go_testflags.sh
	bash scripts/test_go_testflags.sh
	bash -n scripts/test_tmpdir.sh scripts/test_tmpdir_ownership.sh scripts/run_tests.sh scripts/test_run_tests_reclaim.sh scripts/sweep_test_tmpdir.sh scripts/test_sweep_test_tmpdir.sh
	bash -n scripts/check_model_catalog_update.sh
	bash -n scripts/test_model_catalog_check.sh
	bash -n scripts/check_deadcode.sh scripts/test_check_deadcode.sh
	bash -n scripts/check_ci_race.sh scripts/test_check_ci_race.sh
	bash -n scripts/install.sh scripts/test_install.sh
	bash -n scripts/release_notes.sh scripts/test_release_notes.sh
	bash -n .githooks/pre-push scripts/test_pre_push.sh scripts/run_beside.sh scripts/test_run_beside.sh
	bash scripts/test_run_beside.sh
	bash scripts/test_tmpdir_ownership.sh
	bash scripts/test_run_tests_reclaim.sh
	bash scripts/test_sweep_test_tmpdir.sh
	bash scripts/test_model_catalog_check.sh
	bash scripts/test_check_deadcode.sh
	bash scripts/test_check_ci_race.sh
	bash scripts/test_install.sh
	bash scripts/test_release_notes.sh
	bash scripts/test_pre_push.sh

model-catalog-check:
	./scripts/check_model_catalog_update.sh

bench-tui:
	./scripts/bench_tui_regression.sh

clean:
	rm -f chord chord.exe coverage.* *.out *.test
