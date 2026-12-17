SHELL       := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "0.1.0-dev")
COMMIT      ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "none")
BUILD_DATE  ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
GOLANGCI    ?= go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
LDFLAGS     := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(BUILD_DATE)

.PHONY: help build test test-integration lint fmt vuln dag lint-webui seatbelt-smoke notarize-check ci clean

help: ## Show available targets
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
	  awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

build: ## Build static CGO_ENABLED=0 darwin/arm64 qwg-agent and check Mach-O dylibs
	@mkdir -p bin
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -mod=readonly -ldflags "$(LDFLAGS)" -o bin/qwg-agent ./cmd/qwg-agent
	@echo "== otool -L Mach-O dylib check =="
	@bad=$$(otool -L bin/qwg-agent | tail -n +2 | awk '{print $$1}' | grep -Ev '^(/usr/lib/libSystem\.B\.dylib|/usr/lib/libresolv\.9\.dylib|/System/Library/Frameworks/CoreFoundation\.framework/Versions/A/CoreFoundation|/System/Library/Frameworks/Security\.framework/Versions/A/Security)$$' || true); \
	if [[ -n "$$bad" ]]; then \
	  echo "FAIL: non-system dynamic libraries linked:"; echo "$$bad"; exit 1; \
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

lint: dag lint-webui ## Run golangci-lint v2, package DAG gate, and WebUI lint gate
	$(GOLANGCI) run ./...

fmt: ## Format Go sources with gofumpt and goimports
	$(GOLANGCI) fmt ./...

vuln: ## Scan Go module graph for known vulnerabilities
	@if command -v govulncheck >/dev/null 2>&1; then \
	  govulncheck ./...; \
	else \
	  echo "WARN: govulncheck not installed (go install golang.org/x/vuln/cmd/govulncheck@latest)"; \
	fi

seatbelt-smoke: ## Run real macOS 26 sandbox-exec Seatbelt smoke verification
	./scripts/seatbelt_smoke.sh

notarize-check: build ## Verify hardened-runtime codesign (and notarytool when credentials are set)
	./scripts/notarize_check.sh bin/qwg-agent

ci: lint test build seatbelt-smoke ## Run full local/CI verification pipeline

clean: ## Remove generated build artifacts
	rm -rf bin out coverage.out
