GO ?= go
GOFLAGS ?= -trimpath

.PHONY: all tidy vet test build build-frontend build-agent build-cli build-core build-fphelper clean run-core run-agent generate-rpc check-rpc package package-adhoc check-icon lint lint-go lint-frontend fmt fmt-check

all: tidy vet test build

tidy:
	$(GO) mod tidy

vet:
	$(GO) vet ./...

test:
	$(GO) test ./...

# Code checks. `make lint` is the entry point: Go formatting + vet
# (+ golangci-lint when installed, see below) and the frontend
# typecheck. No tooling is installed automatically.
lint: lint-go lint-frontend

lint-go: fmt-check vet
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run ./...; \
	else \
		echo "golangci-lint not found in PATH — skipped (gofmt + vet still enforced)."; \
		echo "Install it with:"; \
		echo "  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest"; \
	fi

lint-frontend:
	@if [ -x frontend/node_modules/.bin/tsc ]; then \
		cd frontend && ./node_modules/.bin/tsc -b; \
	else \
		echo "frontend/node_modules is missing — typecheck skipped. Run 'npm install' in frontend/ first."; \
	fi

# fmt-check fails when any Go file is not gofmt-clean.
# Fix with `make fmt` (or `gofmt -w <file>`).
fmt-check:
	@test -z "$$(gofmt -l cmd internal)" || { echo "gofmt: these files need formatting:"; gofmt -l cmd internal; echo "Fix with: make fmt"; exit 1; }

fmt:
	gofmt -w cmd internal

build: build-frontend build-agent build-cli build-fphelper build-core

build-frontend:
	cd frontend && npm install && npm run build

# Regenerate the typed RPC client (frontend/src/rpc.ts) from
# app.DesktopService after changing it or any type it reaches.
# check-rpc fails when rpc.ts is stale (CI-style guard).
generate-rpc:
	$(GO) run ./cmd/genrpc

check-rpc:
	$(GO) run ./cmd/genrpc -check

build-agent:
	CGO_ENABLED=0 $(GO) build $(GOFLAGS) -o build/zy-drive-agent ./cmd/agent

build-cli:
	$(GO) build $(GOFLAGS) -o build/zy-drive ./cmd/cli

# Go core for the Swift shell (docs/swift-shell-plan.md).
# Official pro build: make build-core GOFLAGS="-trimpath -tags pro"
# with zy-drive-pro replaced to the local checkout.
build-core:
	CGO_ENABLED=0 $(GO) build $(GOFLAGS) -o build/zydrive-core ./cmd/core

build-fphelper:
	CGO_ENABLED=0 $(GO) build $(GOFLAGS) -o build/zydrive-fpdaemon ./cmd/fphelper

# Run the Go core alone (dev): serves the built frontend and the
# RPC interface on loopback without the Swift shell. Auth is off
# when ZYDRIVE_CORE_TOKEN is unset — local dev only.
run-core: build-frontend build-core
	./build/zydrive-core --config-dir $(HOME)/.config/zy-drive --frontend-dir frontend/dist

run-agent: build-agent
	./build/zy-drive-agent --addr 127.0.0.1:8080 --config-dir $(HOME)/.config/zy-drive-agent

# macOS .app（Swift 壳 + Go 核心 + File Provider 扩展，架构
# §8.7）：正式包走 package（需先 export ZYDRIVE_SIGN_IDENTITY，
# 证书见 scripts/make-signing-cert.sh）；package-adhoc 仅本机
# 测试、不能分发。图标缺失时先生成：
#   node scripts/visual-check/export-logo-png.mjs
check-icon:
	@test -f resources/icon.png || { echo "resources/icon.png is missing — the .app would get a generic icon."; echo "Regenerate it first (PNG is binary and cannot be pushed to the repo):"; echo "  node scripts/visual-check/export-logo-png.mjs"; exit 1; }
	@python3 -c "import struct,sys; d=open('resources/icon.png','rb').read(24); w,h=struct.unpack('>II',d[16:24]); sys.exit(0 if w==h else 1)" 2>/dev/null || { echo "resources/icon.png is not square — the Dock icon would be squeezed. Regenerate it:"; echo "  node scripts/visual-check/export-logo-png.mjs"; exit 1; }

package:
	bash scripts/package-macos.sh $(PACKAGE_ARGS)

package-adhoc:
	bash scripts/package-macos.sh --adhoc $(PACKAGE_ARGS)

clean:
	rm -rf build
