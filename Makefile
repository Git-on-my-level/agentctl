SHELL := /bin/sh

GO ?= go
PYTHON ?= python3
GOVULNCHECK ?= govulncheck
BINARY_NAME ?= agentctl
MAIN_PKG ?= ./cmd/agentctl
BUILD_DIR ?= build
DIST_DIR ?= dist
SCRIPTS_DIR := scripts
BIN := $(BUILD_DIR)/$(BINARY_NAME)

# These flags keep paths, VCS stamping, and linker symbol tables out of a
# release binary.  A caller may add flags through GOFLAGS/LDFLAGS.
GOFLAGS ?= -trimpath -buildvcs=false
LDFLAGS ?= -s -w -X main.version=$(VERSION)
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || printf '%s' dev)
COMMIT ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null || printf '%s' unknown)
CODESIGN_IDENTIFIER ?= io.agentctl.agentctl
CODESIGN_IDENTITY ?= auto

.PHONY: all ci pre-push hooks security vuln-check fmt fmt-check vet test test-race build check-ids check-schemas check-config-removals check-links check-scripts check-portable-assets check-distribution check-release-skew release release-publish check-release-security \
	install uninstall clean

all: ci

ci: fmt-check vet test check-ids check-schemas check-config-removals check-links check-scripts check-portable-assets check-distribution check-release-skew build

# Keep the local push gate bounded while reusing the same checks as CI. Hosted
# CI remains authoritative for distribution validators, builds, race tests, and
# the network-backed vulnerability scan.
pre-push: fmt-check vet test check-ids check-schemas check-config-removals check-links check-scripts check-portable-assets

hooks:
	git config core.hooksPath .githooks

# Security checks are separate from ci because they query the live Go
# vulnerability database. CI installs the pinned scanner; local callers should
# install it explicitly so an ordinary `make ci` never hides a network fetch.
security: vuln-check

vuln-check:
	@command -v '$(GOVULNCHECK)' >/dev/null 2>&1 || { \
		echo 'govulncheck is required; install golang.org/x/vuln/cmd/govulncheck@v1.6.0' >&2; exit 1; \
	}
	'$(GOVULNCHECK)' ./...

fmt:
	@files="$$(find . -type f -name '*.go' -not -path './vendor/*' -not -path './.git/*')"; \
	if [ -n "$$files" ]; then gofmt -w $$files; fi

fmt-check:
	@files="$$(find . -type f -name '*.go' -not -path './vendor/*' -not -path './.git/*')"; \
	if [ -n "$$files" ]; then \
		bad="$$(gofmt -l $$files)"; \
		if [ -n "$$bad" ]; then printf '%s\n' "Go files need gofmt:" $$bad >&2; exit 1; fi; \
	fi

vet:
	@test -f go.mod || { echo 'go.mod is required for vet' >&2; exit 1; }
	GOFLAGS='$(GOFLAGS)' $(GO) vet ./...

# Tests run with an isolated HOME and XDG roots (see scripts/go-hermetic.sh) so
# the operator's live config cannot change results. CI gets the same behaviour
# from a fresh runner.
test:
	@test -f go.mod || { echo 'go.mod is required for tests' >&2; exit 1; }
	GOFLAGS='$(GOFLAGS)' GO='$(GO)' $(SCRIPTS_DIR)/go-hermetic.sh $(GO) test ./...

# Exercise the stateful and process-lifecycle packages under the race detector
# without imposing the cost on every local `make ci` invocation.
test-race:
	@test -f go.mod || { echo 'go.mod is required for race tests' >&2; exit 1; }
	GOFLAGS='$(GOFLAGS)' GO='$(GO)' $(SCRIPTS_DIR)/go-hermetic.sh $(GO) test -race ./tools/checkpoint ./cmd/agentctl ./internal/admission ./internal/anxrun ./internal/fanout ./internal/store ./internal/adapter ./internal/diagnostic ./internal/supervisor ./internal/portableasset ./internal/updatecheck

check-ids:
	$(PYTHON) $(SCRIPTS_DIR)/id-reference.py

build:
	@test -f go.mod || { echo 'go.mod is required for build' >&2; exit 1; }
	@mkdir -p '$(BUILD_DIR)'
	GOFLAGS='$(GOFLAGS)' $(GO) build -trimpath -buildvcs=false -ldflags '$(LDFLAGS)' -o '$(BIN)' '$(MAIN_PKG)'

check-schemas:
	$(PYTHON) tests/validators/test_schema_json.py
	$(PYTHON) tests/validators/test_config_removals.py
	$(PYTHON) $(SCRIPTS_DIR)/check-schemas.py

# A release may not remove a config key or value unless docs/config-key-removals.json
# records it, so operators know what to delete from host bundles before upgrading.
check-config-removals:
	$(PYTHON) $(SCRIPTS_DIR)/check-config-removals.py

check-links:
	$(PYTHON) $(SCRIPTS_DIR)/check-links.py

check-scripts:
	@if command -v shellcheck >/dev/null 2>&1; then shellcheck $(SCRIPTS_DIR)/*.sh .githooks/*; else bash -n $(SCRIPTS_DIR)/*.sh .githooks/*; fi
	$(PYTHON) -m unittest discover -s $(SCRIPTS_DIR) -p 'test_*.py'
	tests/validators/test_go_hermetic.sh

# Runs the previous release beside this tree across a real binary swap. Not part
# of pre-push because it builds a second release.
check-release-skew:
	@$(SCRIPTS_DIR)/check-release-skew.sh

check-portable-assets:
	@test -f go.mod || { echo 'go.mod is required for portable asset checks' >&2; exit 1; }
	GOFLAGS='$(GOFLAGS)' GO='$(GO)' $(SCRIPTS_DIR)/go-hermetic.sh $(GO) test ./internal/portableasset -run TestEmbeddedDistributionMatchesCanonicalSources -count=1

check-distribution:
	$(PYTHON) tests/validators/test_release_publication.py
	tests/validators/test_distributions.sh
	tests/validators/test_install_scripts.sh
	tests/validators/test_public_default.sh
	@if [ -x tests/validators/test_supervisor_scripts.sh ]; then tests/validators/test_supervisor_scripts.sh; fi
	@if [ -x tests/validators/test_systemd_supervisor_scripts.sh ]; then tests/validators/test_systemd_supervisor_scripts.sh; fi

release:
	VERSION='$(VERSION)' COMMIT='$(COMMIT)' MAIN_PKG='$(MAIN_PKG)' \
		CODESIGN_IDENTIFIER='$(CODESIGN_IDENTIFIER)' CODESIGN_IDENTITY='$(CODESIGN_IDENTITY)' \
		$(SCRIPTS_DIR)/build-release.sh --output-dir '$(DIST_DIR)'

release-publish:
	@test -n '$(TAG)' || { echo 'usage: make release-publish TAG=vX.Y.Z' >&2; exit 2; }
	$(SCRIPTS_DIR)/release-from-tag.sh '$(TAG)'

# Scan the exact release binaries, including the standard library compiled
# into them. Run this after `make release`; it does not alter the archives.
check-release-security:
	@command -v '$(GOVULNCHECK)' >/dev/null 2>&1 || { \
		echo 'govulncheck is required; install golang.org/x/vuln/cmd/govulncheck@v1.6.0' >&2; exit 1; \
	}
	GOVULNCHECK='$(GOVULNCHECK)' PYTHON='$(PYTHON)' \
		CODESIGN_IDENTIFIER='$(CODESIGN_IDENTIFIER)' CODESIGN_IDENTITY='$(CODESIGN_IDENTITY)' \
		$(SCRIPTS_DIR)/check-release-security.sh '$(DIST_DIR)'

install: build
	$(SCRIPTS_DIR)/install.sh --binary '$(BIN)' --force

uninstall:
	$(SCRIPTS_DIR)/uninstall.sh $(if $(FORCE),--force,)

clean:
	@rm -rf '$(BUILD_DIR)'
