# GoProxy convenience targets.
# Requires: go on PATH (see core/RUNBOOK.md for PATH hints).

GO ?= go
CORE_DIR := core
DEB_SCRIPT := packaging/linux/build-deb.sh

.PHONY: core core-test core-clean linux-deb clean

core:
	cd $(CORE_DIR) && $(GO) build -trimpath -ldflags '-s -w' -o goproxyd ./cmd/goproxyd

core-test:
	cd $(CORE_DIR) && $(GO) test ./... && $(GO) vet ./...

linux-deb:
	bash $(DEB_SCRIPT)

clean:
	rm -rf $(CORE_DIR)/goproxyd packaging/linux/out packaging/linux/stage packaging/linux/.cache
