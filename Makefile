.PHONY: build test fmt check-format vet reader-host check-reader-artifacts package package-host package-file verify-package verify-package-host sdk-check clean

BIN := bin/kandev-session-cost
VERSION := 0.25.0
PACKAGE_MANIFEST ?= manifest.yaml
PACK_GOFLAGS ?= $(GOFLAGS)
STAGE := .build/stage
PKG_OUT := kandev-session-cost-$(VERSION).tar.gz
KANDEV_PACK_ROOT ?= ../kandev-pack
KANDEV_PACK_BACKEND = $(abspath $(KANDEV_PACK_ROOT))/apps/backend
RUST_TARGET_DIR ?= $(CURDIR)/.build/cargo
READER_ARTIFACTS := .build/readers
HOST_PLATFORM := $(shell go env GOOS)-$(shell go env GOARCH)
HOST_READER := $(READER_ARTIFACTS)/source-reader-$(HOST_PLATFORM).bin
HOST_READER_BUILD := $(RUST_TARGET_DIR)/release/session-cost-source-reader$(shell go env GOEXE)

## Build the pinned source reader and plugin binary for this machine.
build: sdk-check reader-host
	scripts/build-plugin.sh "$(shell go env GOOS)" "$(shell go env GOARCH)" "$(HOST_READER)" "$(BIN)" --debug

## Build the pinned Rust reader for this machine and stage it for embedding.
reader-host:
	cargo build --manifest-path reader-rs/Cargo.toml --target-dir "$(RUST_TARGET_DIR)" --release --locked
	mkdir -p "$(READER_ARTIFACTS)"
	cp "$(HOST_READER_BUILD)" "$(HOST_READER)"

## Confirm that CI supplied all native source-reader binaries for packaging.
check-reader-artifacts:
	@set -eu; \
		for platform in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64 windows-amd64; do \
			artifact="$(READER_ARTIFACTS)/source-reader-$$platform.bin"; \
			if [ ! -s "$$artifact" ]; then \
				printf 'missing native source-reader artifact: %s\n' "$$artifact" >&2; \
				printf '%s\n' 'Build artifacts on the native runners listed in .github/workflows/build.yml.' >&2; \
				exit 1; \
			fi; \
		done

## Check installed SDK metadata against the manifest host floor and API version.
sdk-check:
	go run github.com/kdlbs/kandev/pluginsdk/cmd/kandev-sdk-check@v0.13.0 --manifest manifest.yaml

## Run Go, browser-bundle, package-verifier, and release-version checks.
test:
	python3 scripts/test-stable-sdk.py
	cargo test --manifest-path reader-rs/Cargo.toml --target-dir "$(RUST_TARGET_DIR)" --locked
	go test ./server/...
	node --test test/*.test.mjs
	node --check ui/bundle.js
	sh scripts/test-verify-package.sh
	sh scripts/test-verify-release-version.sh

fmt:
	gofmt -l .

check-format:
	@test -z "$$(gofmt -l .)" || { echo "gofmt needed:"; gofmt -l .; exit 1; }

vet:
	go vet ./server/...

## Build every plugin platform using source-reader binaries built on native CI runners.
package: sdk-check assemble

.PHONY: assemble assemble-host
assemble: check-reader-artifacts
	rm -rf $(STAGE)
	mkdir -p $(STAGE)/server
	cp "$(PACKAGE_MANIFEST)" $(STAGE)/manifest.yaml
	cp -r ui $(STAGE)/ui
	scripts/build-plugin.sh linux amd64 $(READER_ARTIFACTS)/source-reader-linux-amd64.bin $(STAGE)/server/plugin-linux-amd64
	scripts/build-plugin.sh linux arm64 $(READER_ARTIFACTS)/source-reader-linux-arm64.bin $(STAGE)/server/plugin-linux-arm64
	scripts/build-plugin.sh darwin amd64 $(READER_ARTIFACTS)/source-reader-darwin-amd64.bin $(STAGE)/server/plugin-darwin-amd64
	scripts/build-plugin.sh darwin arm64 $(READER_ARTIFACTS)/source-reader-darwin-arm64.bin $(STAGE)/server/plugin-darwin-arm64
	scripts/build-plugin.sh windows amd64 $(READER_ARTIFACTS)/source-reader-windows-amd64.bin $(STAGE)/server/plugin-windows-amd64.exe
	cd "$(KANDEV_PACK_BACKEND)" && GOFLAGS="$(PACK_GOFLAGS)" go run ./cmd/plugin-pack -dir $(CURDIR)/$(STAGE) -out $(CURDIR)/$(PKG_OUT)
	rm -rf $(STAGE)
	@echo "Wrote $(PKG_OUT)"

## Package only the current platform, building its source reader locally.
package-host: sdk-check assemble-host

assemble-host: reader-host
	rm -rf $(STAGE)
	mkdir -p $(STAGE)/server
	cp "$(PACKAGE_MANIFEST)" $(STAGE)/manifest.yaml
	cp -r ui $(STAGE)/ui
	scripts/build-plugin.sh "$$(go env GOOS)" "$$(go env GOARCH)" "$(HOST_READER)" "$(STAGE)/server/plugin-$$(go env GOOS)-$$(go env GOARCH)$$(go env GOEXE)"
	cd "$(KANDEV_PACK_BACKEND)" && GOFLAGS="$(PACK_GOFLAGS)" go run ./cmd/plugin-pack -dir $(CURDIR)/$(STAGE) -out $(CURDIR)/$(PKG_OUT) -platform-only
	rm -rf $(STAGE)
	@echo "Wrote $(PKG_OUT)"

package-file:
	@printf '%s\n' "$(PKG_OUT)"

## Package for this machine and check its manifest, exact file list, and hashes.
verify-package-host: package-host
	@set -eu; \
		tmp="$$(mktemp -d)"; \
		trap 'rm -rf "$$tmp"' EXIT; \
		tar -xzf "$(PKG_OUT)" -C "$$tmp"; \
		sh scripts/verify-package.sh "$$tmp" host "$$(go env GOOS)-$$(go env GOARCH)"

## Build every declared platform and check its manifest, exact file list, and hashes.
verify-package: package
	sh scripts/verify-install.sh "$(KANDEV_PACK_BACKEND)" "$(CURDIR)/$(PKG_OUT)"
	@set -eu; \
		tmp="$$(mktemp -d)"; \
		trap 'rm -rf "$$tmp"' EXIT; \
		tar -xzf "$(PKG_OUT)" -C "$$tmp"; \
		sh scripts/verify-package.sh "$$tmp" full

clean:
	rm -rf bin $(STAGE) .build kandev-session-cost-*.tar.gz server/reader_assets

.PHONY: preview-check preview-package-host preview-verify-package
preview-check:
	sh scripts/test-preview-sdk.sh
	sh scripts/preview-sdk.sh check

preview-package-host:
	sh scripts/preview-sdk.sh host

preview-verify-package:
	sh scripts/preview-sdk.sh full
