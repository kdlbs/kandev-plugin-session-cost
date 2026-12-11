.PHONY: build test fmt check-format vet package package-host package-file verify-package verify-package-host sdk-check draft-sdk-check clean

SDK_BUILD_PREREQUISITE ?= sdk-check

BIN := bin/kandev-session-cost
VERSION := 0.8.0
STAGE := .build/stage
PKG_OUT := kandev-session-cost-$(VERSION).tar.gz
KANDEV_PACK_ROOT ?= ../kandev-pack
KANDEV_PACK_BACKEND = $(abspath $(KANDEV_PACK_ROOT))/apps/backend

## Build the plugin binary for this machine during development.
build: $(SDK_BUILD_PREREQUISITE)
	mkdir -p bin
	go build -o $(BIN) ./server

## Check installed SDK metadata against the manifest host floor and API version.
sdk-check:
	go run github.com/kdlbs/kandev/pluginsdk/cmd/kandev-sdk-check@v0.8.0 --manifest manifest.yaml

## Draft packages use the SDK and packer from the same commit.
draft-sdk-check:
	@set -eu; \
		sdk=github.com/kdlbs/kandev/pluginsdk; \
		version=$$(go list -m -f '{{if not .Replace}}{{.Version}}{{end}}' "$$sdk"); \
		test -n "$$version"; \
		metadata=$$(go mod download -json "$$sdk@$$version"); \
		info=$$(printf '%s\n' "$$metadata" | jq -er '.Info'); \
		revision=$$(jq -er '.Origin | select(.Subdir == "pluginsdk") | .Hash' "$$info"); \
		test "$$revision" = "$$(cat .kandev-pack-ref)" || { printf '%s\n' 'Draft SDK and packer revisions must match' >&2; exit 1; }

## Run Go, browser-bundle, package-verifier, and release-version checks.
test:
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

## Build every platform declared by manifest.yaml and package the plugin with
## backend-owned plugin-pack from the separately pinned tooling checkout.
package: $(SDK_BUILD_PREREQUISITE)
	rm -rf $(STAGE)
	mkdir -p $(STAGE)/server
	cp manifest.yaml $(STAGE)/manifest.yaml
	cp -r ui $(STAGE)/ui
	GOOS=linux   GOARCH=amd64 go build -o $(STAGE)/server/plugin-linux-amd64       ./server
	GOOS=linux   GOARCH=arm64 go build -o $(STAGE)/server/plugin-linux-arm64       ./server
	GOOS=darwin  GOARCH=amd64 go build -o $(STAGE)/server/plugin-darwin-amd64      ./server
	GOOS=darwin  GOARCH=arm64 go build -o $(STAGE)/server/plugin-darwin-arm64      ./server
	GOOS=windows GOARCH=amd64 go build -o $(STAGE)/server/plugin-windows-amd64.exe ./server
	cd "$(KANDEV_PACK_BACKEND)" && go run ./cmd/plugin-pack -dir $(CURDIR)/$(STAGE) -out $(CURDIR)/$(PKG_OUT)
	rm -rf $(STAGE)
	@echo "Wrote $(PKG_OUT)"

## Package only the current platform for faster local iteration.
package-host: $(SDK_BUILD_PREREQUISITE)
	rm -rf $(STAGE)
	mkdir -p $(STAGE)/server
	cp manifest.yaml $(STAGE)/manifest.yaml
	cp -r ui $(STAGE)/ui
	go build -o $(STAGE)/server/plugin-$$(go env GOOS)-$$(go env GOARCH)$$(go env GOEXE) ./server
	cd "$(KANDEV_PACK_BACKEND)" && go run ./cmd/plugin-pack -dir $(CURDIR)/$(STAGE) -out $(CURDIR)/$(PKG_OUT) -platform-only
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
	@set -eu; \
		tmp="$$(mktemp -d)"; \
		trap 'rm -rf "$$tmp"' EXIT; \
		tar -xzf "$(PKG_OUT)" -C "$$tmp"; \
		sh scripts/verify-package.sh "$$tmp" full

clean:
	rm -rf bin $(STAGE) kandev-session-cost-*.tar.gz
