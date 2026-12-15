# GoProxy convenience targets.
# Requires: go on PATH (see core/RUNBOOK.md for PATH hints).

GO ?= go
CORE_DIR := core
DEB_SCRIPT := packaging/linux/build-deb.sh

.PHONY: core core-test core-clean linux-deb clean check fmt-check vet test-race test-offline

core:
	cd $(CORE_DIR) && $(GO) build -trimpath -ldflags '-s -w' -o goproxyd ./cmd/goproxyd

core-test:
	cd $(CORE_DIR) && $(GO) test ./... && $(GO) vet ./...

linux-deb:
	bash $(DEB_SCRIPT)

# Tray package needs ayatana-appindicator3. Hosts that only ship the classic
# appindicator3 use the compat shim (core/internal/tray/pkgconfig); when the
# native ayatana .pc is installed (CI installs it), no override is applied.
TRAY_ENV := $(if $(shell pkg-config --exists ayatana-appindicator3-0.1 && echo yes),,PKG_CONFIG_PATH=$(CURDIR)/core/internal/tray/pkgconfig CGO_CFLAGS=-I/tmp/ayatana-compat)

check: fmt-check vet test-race

fmt-check:
	@test -z "$$(gofmt -l core)" || (gofmt -l core; exit 1)

vet:
	cd $(CORE_DIR) && $(TRAY_ENV) go vet ./...

test-race:
	cd $(CORE_DIR) && $(TRAY_ENV) go test -race -count=1 ./...

# Needs unprivileged user namespaces (unshare -rn).
test-offline:
	cd $(CORE_DIR) && unshare -rn sh -c 'ip link set lo up && $(TRAY_ENV) go test -count=1 ./...'

clean:
	rm -rf $(CORE_DIR)/goproxyd packaging/linux/out packaging/linux/stage packaging/linux/.cache
