# SPDX-License-Identifier: Apache-2.0

GO ?= $(shell command -v go 2>/dev/null || echo $(HOME)/.local/go/bin/go)
GOCOGNIT ?= $(shell $(GO) env GOPATH)/bin/gocognit
CGO_ENABLED ?= 0

.PHONY: all binaries studio vmfe noca guest guest-windows install-desktop quickstart quickstart-vgsp test test-go test-rust test-shell clippy vet cognit docs-check e2e-studio e2e-linux e2e-vgsp clean

all: binaries

binaries: studio vmfe noca

studio:
	@mkdir -p bin
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build -o bin/noca-studio ./cmd/noca-studio

vmfe:
	@mkdir -p bin
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build -o bin/vmfe ./cmd/vmfe

noca:
	@mkdir -p bin
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build -o bin/noca .

install-desktop: binaries
	@mkdir -p $(HOME)/.local/bin $(HOME)/.local/share/applications $(HOME)/.local/share/icons/hicolor/scalable/apps $(HOME)/.local/share/noca-studio/assets
	install -m 755 bin/noca-studio bin/vmfe bin/noca $(HOME)/.local/bin/
	rm -rf $(HOME)/.local/share/noca-studio/assets/guest $(HOME)/.local/share/noca-studio/assets/scripts $(HOME)/.local/share/noca-studio/assets/examples
	cp -R guest scripts examples $(HOME)/.local/share/noca-studio/assets/
	rm -rf $(HOME)/.local/share/noca-studio/assets/guest/vmfe-guest/target
	cp desktop/noca-studio.svg $(HOME)/.local/share/icons/hicolor/scalable/apps/noca-studio.svg
	sed -e 's|^Exec=noca-studio|Exec=$(HOME)/.local/bin/noca-studio|' -e 's|^Icon=noca-studio|Icon=$(HOME)/.local/share/icons/hicolor/scalable/apps/noca-studio.svg|' desktop/noca-studio.desktop > $(HOME)/.local/share/applications/noca-studio.desktop
	@echo "Installed noca-studio, vmfe, noca, assets, SVG icon, and desktop launcher"

quickstart:
	bash scripts/quickstart.sh

quickstart-vgsp:
	bash scripts/quickstart.sh --with-vgsp --load-vgsp

RUST_REMAP := --remap-path-prefix=$(HOME)=/build --remap-path-prefix=$(CURDIR)=/src

guest:
	cd guest/vmfe-guest && RUSTFLAGS="$(RUST_REMAP)" cargo build --release
	@mkdir -p guest/bin
	cp guest/vmfe-guest/target/release/vmfe-guest guest/bin/vmfe-guest

guest-windows:
	cd guest/vmfe-guest && RUSTFLAGS="$(RUST_REMAP)" cargo build --release --target x86_64-pc-windows-gnu
	@mkdir -p guest/bin
	cp guest/vmfe-guest/target/x86_64-pc-windows-gnu/release/vmfe-guest.exe guest/bin/vmfe-guest.exe

test-go:
	CGO_ENABLED=1 $(GO) test -race -p 4 ./...

test-rust:
	cd guest/vmfe-guest && cargo test

test-shell:
	python3 -m unittest discover -s tests -p 'test_*.py' -v

clippy:
	cd guest/vmfe-guest && cargo clippy --all-targets -- -D warnings

test: test-rust test-shell test-go

vet:
	CGO_ENABLED=$(CGO_ENABLED) $(GO) vet ./...

cognit:
	$(GOCOGNIT) -test -over 15 $$(find . -name '*.go' -not -path './.git/*')

docs-check: noca
	python3 hosted_docs/scripts/render_cli_reference.py --binary bin/noca --check

e2e-studio: binaries
	bash live_tests/studio/e2e_studio_test.sh

e2e-linux: binaries
	bash live_tests/libvirt/e2e_libvirt_test.sh

e2e-vgsp: binaries
	bash live_tests/libvirt/e2e_vgsp_test.sh

clean:
	rm -rf bin
