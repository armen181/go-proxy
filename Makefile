# GoProxy convenience targets.
# Requires: go on PATH (see docs/runbook.md).

GO ?= go
CORE_DIR := core
DEB_SCRIPT := packaging/linux/build-deb.sh
# The one version number (VERSION file); see scripts/version.sh.
VERSION_STR := $(shell bash scripts/version.sh)

.PHONY: core core-test core-clean linux-deb clean check fmt-check vet lint test-race test-offline docs-check version-test web-check compile-check release

core:
	cd $(CORE_DIR) && $(GO) build -trimpath -ldflags '-s -w -X main.Version=$(VERSION_STR)' -o goproxyd ./cmd/goproxyd

# Release files into dist/ (see docs/runbook.md, "Release").
release:
	bash scripts/release.sh

core-test:
	cd $(CORE_DIR) && $(GO) test ./... && $(GO) vet ./...

linux-deb:
	bash $(DEB_SCRIPT)

# Tray package needs ayatana-appindicator3. Hosts that only ship the classic
# appindicator3 use the in-repo shim (core/cmd/goproxy-tray/shim/include + pkgconfig);
# when the native ayatana .pc is installed (CI installs it), no override applies.
TRAY_ENV := $(if $(shell pkg-config --exists ayatana-appindicator3-0.1 && echo yes),,PKG_CONFIG_PATH=$(CURDIR)/core/cmd/goproxy-tray/shim/pkgconfig CGO_CFLAGS=-I$(CURDIR)/core/cmd/goproxy-tray/shim/include)

# golangci-lint v2 (config: .golangci.yml). Falls back to the go-install location.
GOLANGCI_LINT ?= $(or $(shell command -v golangci-lint 2>/dev/null),$(HOME)/go/bin/golangci-lint)

check: fmt-check vet lint test-race docs-check version-test web-check compile-check

# Checks AGENTS.md against the tree; set OLD_SECRET to also scan for a leaked literal.
docs-check:
	@bash scripts/check-docs.sh

web-check:
	@bash scripts/check-web.sh

version-test:
	@bash scripts/version_test.sh

# GoProxy is not run on Windows or macOS, but it must compile there.
compile-check:
	@cd $(CORE_DIR) && for os in windows darwin; do CGO_ENABLED=0 GOOS=$$os go build -o /dev/null ./cmd/goproxyd || exit 1; done

fmt-check:
	@test -z "$$(gofmt -l core)" || (gofmt -l core; exit 1)

vet:
	cd $(CORE_DIR) && $(TRAY_ENV) go vet ./...

lint:
	cd $(CORE_DIR) && $(TRAY_ENV) $(GOLANGCI_LINT) run ./...

test-race:
	cd $(CORE_DIR) && $(TRAY_ENV) go test -race -count=1 ./...

# Needs unprivileged user namespaces (unshare -rn).
test-offline:
	cd $(CORE_DIR) && unshare -rn sh -c 'ip link set lo up && $(TRAY_ENV) go test -count=1 ./...'

clean:
	rm -rf $(CORE_DIR)/goproxyd packaging/linux/out packaging/linux/stage packaging/linux/.cache
