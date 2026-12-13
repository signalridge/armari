# armari 的常用检查。在仓库根目录运行：make check
SHELL := /bin/bash
.SHELLFLAGS := -o pipefail -ec
export CGO_ENABLED := 0

.PHONY: check release-check fmt vet test test-web test-python test-scripts race typecheck build-web generate assets assets-check notices notices-check check-licenses repo-check icons build build-headless dist-headless measure outdated ui-lint acceptance

check: fmt vet test typecheck test-web test-python test-scripts generate assets-check notices-check repo-check

release-check: check check-licenses

fmt:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt:"; echo "$$out"; exit 1; fi

vet:
	go vet ./...
	GOOS=darwin GOARCH=amd64 go vet ./...
	GOOS=darwin GOARCH=arm64 go vet ./...
	GOOS=windows GOARCH=amd64 go vet ./...
	GOOS=windows GOARCH=arm64 go vet ./...
	GOOS=linux GOARCH=amd64 go vet ./...
	GOOS=linux GOARCH=arm64 go vet ./...

test:
	go test -count=1 ./...

race:
	CGO_ENABLED=1 go test -race -timeout 15m -count=1 ./...

typecheck:
	bun run typecheck

test-web:
	bun test src

test-python:
	python3 -m unittest discover -s eval -p "test_*.py"

# Stub-based desktop-test.sh test: needs no app and no AeroSpace (a fake aerospace is injected).
test-scripts:
	bash scripts/desktop-test.test.sh

build-web:
	bun run build:web

# The generated bindings, locale accessors, and compressed embedded assets must match sources.
generate:
	bunx mygo i18n check >/dev/null
	bunx mygo generate >/dev/null
	go run ./internal/tools/armari-gen
	go run ./internal/tools/gen-assets
	git diff --exit-code -- src/mygo.ts src/locales.ts locales/catalog_gen.go contracts/ops.lock.json src/api/ops.gen.ts src/api/actions.gen.ts src/api/errs.gen.ts internal/platform/pdfiumwasm/pdfium.wasm.gz

assets:
	go run ./internal/tools/gen-assets

assets-check:
	go run ./internal/tools/gen-assets -check

notices:
	go run ./internal/tools/gen-notices

notices-check:
	go run ./internal/tools/gen-notices -check -report-only

check-licenses:
	go run ./internal/tools/gen-notices -check-licenses

repo-check:
	go run ./internal/tools/repo-check

icons:
	go run ./internal/tools/gen-icons

build:
	MYGO_LDFLAGS="-X main.appVersion=$(VERSION)$(if $(MYGO_LDFLAGS), $(MYGO_LDFLAGS))" bun run build -- -version "$(VERSION)"

build-headless:
	bun run typecheck
	@trap 'find internal/transport/httpapi/webui/dist -mindepth 1 ! -name .placeholder -delete' EXIT; \
	bunx vite build --base=/ui/ --outDir internal/transport/httpapi/webui/dist --emptyOutDir=false && \
	for f in internal/transport/httpapi/webui/dist/assets/pdfium-*.wasm; do [ -f "$$f" ] && rm -f "$$f" && : > "$$f.shared"; done && \
	find internal/transport/httpapi/webui/dist -type f ! -name .placeholder ! -name '*.gz' ! -name '*.shared' -exec gzip -9 -n {} + && \
	mkdir -p build && \
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.appVersion=$(VERSION)" -o build/armari .

# Reproducible linux/amd64 + linux/arm64 tarballs and SHA256SUMS in build/release (VERSION=1.2.3).
VERSION ?= 0.0.0-dev
dist-headless:
	./scripts/release-tarballs.sh $(VERSION)

measure:
	./scripts/measure-build.sh

# Direct Go dependencies and frontend packages that have a newer release.
# modernc.org/libc and memory follow modernc.org/sqlite and are not upgraded on their own.
outdated:
	@go list -m -u -f '{{if and (not .Indirect) .Update}}{{.Path}} {{.Version}} -> {{.Update.Version}}{{end}}' all | sed '/^$$/d'
	@bun outdated || true

.PHONY: memtest
memtest: ## OS-level memory assertions (run on an otherwise idle machine)
	ARMARI_MEMTEST=1 CGO_ENABLED=0 go test -count=1 -run "TestFixPipeline_E2E4" ./internal/domain/scrape

# Automated headless Web UI audit (not included in `make check` because it downloads real arXiv PDFs and drives headless Chromium).
ui-lint: build-headless
	CGO_ENABLED=0 go run ./internal/tools/ui-lint

# Local real-environment acceptance: real binary, loopback only, temp dirs, self-signed certs (docs/acceptance.md).
# Not part of `make check`; fetches 3 public arXiv PDFs for the sync scenarios.
ACCEPTANCE_LOG_DIR ?= $(CURDIR)/build/acceptance
acceptance:
	@mkdir -p "$(ACCEPTANCE_LOG_DIR)"
	ARMARI_ACCEPTANCE_LOG_DIR="$(ACCEPTANCE_LOG_DIR)" go test -tags acceptance -run '^TestAcceptance' -count=1 -v -timeout 40m ./internal/e2e/
