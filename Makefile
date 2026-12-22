SHELL       := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

VERSION             ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "0.1.0-dev")
COMMIT              ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "none")
BUILD_DATE          ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
GOLANGCI_VERSION    ?= v2.16.0
GOLANGCI            ?= go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
GOVULNCHECK_VERSION ?= v1.11.0
GOVULNCHECK         ?= go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
LDFLAGS             := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(BUILD_DATE)

.PHONY: help build test test-integration lint lint-go fmt vuln dag lint-webui check-cross seatbelt-smoke notarize-check install-hooks ci clean

help: ## Show available targets
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
	  awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

build: ## Build static CGO_ENABLED=0 darwin/arm64 qwg-agent and verify Mach-O dylibs
	@mkdir -p bin
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -mod=readonly -ldflags "$(LDFLAGS)" -o bin/qwg-agent ./cmd/qwg-agent
	go run ./scripts/check_macho.go bin/qwg-agent
	@if command -v otool >/dev/null 2>&1; then \
	  echo "== otool -L Mach-O dylib check =="; \
	  bad=$$(otool -L bin/qwg-agent | tail -n +2 | awk '{print $$1}' | grep -Ev '^(/usr/lib/libSystem\.B\.dylib|/usr/lib/libresolv\.9\.dylib|/System/Library/Frameworks/CoreFoundation\.framework/Versions/A/CoreFoundation|/System/Library/Frameworks/Security\.framework/Versions/A/Security)$$' || true); \
	  if [[ -n "$$bad" ]]; then \
	    echo "FAIL: non-system dynamic libraries linked:"; echo "$$bad"; exit 1; \
	  fi; \
	fi
	@echo "built: bin/qwg-agent (CGO_ENABLED=0 darwin/arm64)"

test: ## Run unit test suite with race detector
	go test -race -count=1 ./...

test-integration: ## Run integration tests (real sandbox-exec, SQLite WAL, UDS)
	go test -race -tags=integration -count=1 ./...

dag: ## Verify acyclic L0-L5 package DAG and go.mod allowlist
	./scripts/check_dag.sh

lint-webui: ## Audit embedded Modern Web Platform assets under internal/ui/assets/
	python3 ./scripts/lint_webui.py

lint-go: ## Run golangci-lint v2 across default and integration build tags
	$(GOLANGCI) run ./...
	$(GOLANGCI) run --build-tags=integration ./...

lint: dag lint-webui lint-go ## Run package DAG, WebUI lint, and golangci-lint v2 (default + integration)

fmt: ## Format Go sources with gofumpt and goimports
	$(GOLANGCI) fmt ./...

vuln: ## Scan Go module graph for known vulnerabilities (pinned govulncheck)
	$(GOVULNCHECK) ./...

check-cross: ## Verify all packages and tests compile cleanly for linux/amd64 (CI parity)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -exec=true -run='^$$' ./...

seatbelt-smoke: ## Run real macOS sandbox-exec Seatbelt smoke verification (incl. FD 3)
	./scripts/seatbelt_smoke.sh

notarize-check: build ## Verify hardened-runtime codesign (and notarytool when credentials are set)
	./scripts/notarize_check.sh bin/qwg-agent

install-hooks: ## Configure git core.hooksPath to .githooks (pre-push runs make ci)
	git config core.hooksPath .githooks
	chmod +x .githooks/pre-push
	@echo "installed git hooks from .githooks (core.hooksPath=.githooks)"

ci: lint vuln check-cross test build seatbelt-smoke ## Run full local/CI verification pipeline

clean: ## Remove generated build artifacts
	rm -rf bin out coverage.out
