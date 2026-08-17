# GoProxy convenience targets.
# Requires: go and flutter on PATH (see core/RUNBOOK.md for PATH hints).

GO ?= go
FLUTTER ?= flutter
CORE_DIR := core
APP_DIR := app
DEB_SCRIPT := packaging/linux/build-deb.sh

.PHONY: core core-test core-clean app app-test app-clean linux-deb clean

core:
	cd $(CORE_DIR) && $(GO) build -trimpath -ldflags '-s -w' -o goproxyd ./cmd/goproxyd

core-test:
	cd $(CORE_DIR) && $(GO) test ./... && $(GO) vet ./...

app:
	cd $(APP_DIR) && $(FLUTTER) pub get && $(FLUTTER) build linux --release

app-test:
	cd $(APP_DIR) && $(FLUTTER) analyze && $(FLUTTER) test

linux-deb:
	bash $(DEB_SCRIPT)

clean:
	rm -rf $(CORE_DIR)/goproxyd $(APP_DIR)/build packaging/linux/out packaging/linux/stage packaging/linux/.cache
