BINARY  := mailbox
PKG     := ./...
RELEASE_BRANCH := main
VERSION := 0.0.0
MONOVA  := $(shell which monova 2> /dev/null)
# version.go is package main, so the linker symbol is main.Version (not the full
# import path — the import-path form silently no-ops and leaves Version="dev").
LDFLAGS  = -ldflags="-X main.Version=$(VERSION)"
# RPM needs a concrete version even before any git tag exists.
RPMVERSION := $(shell monova 2>/dev/null || echo 0.0.0)

# Release artifacts (binary tarball + RPM) land here.
DIST   := dist
ARCH   := $(shell go env GOARCH)
RELDIR := $(BINARY)-$(RPMVERSION)-linux-$(ARCH)

export PATH := $(PATH):$(shell go env GOPATH)/bin
# This is a cgo/GTK app: it links against system GTK4/WebKit via pkg-config and
# cannot cross-compile trivially. Build Linux-only with cgo enabled.
export CGO_ENABLED := 1

# check and release depend on their prerequisites running in the listed order.
.NOTPARALLEL:

version:
ifdef MONOVA
override VERSION = $(shell monova)
override LDFLAGS = -ldflags="-X main.Version=$(VERSION)"
else
$(info "Install monova with: grm install jsnjack/monova")
endif

test:
	go test $(PKG)

# The GTK tests (MAILBOX_TEST_GTK=1) on a private virtual screen, bus and
# runtime directory, so nothing they open reaches the desktop. Run every other
# GUI command through scripts/headless-gui.sh too.
# Each test runs in a process of its own: WebKit's default network session
# keeps the XDG directories of the first test that made a WebView, and once
# that test removed them, the next test's web process cannot start.
test-ui:
	@dir=$$(mktemp -d) && go test -c -o "$$dir/ui.test" ./internal/ui && \
	cd internal/ui && status=0 && \
	for t in $$("$$dir/ui.test" -test.list 'GTK$$'); do \
	  echo "==> $$t"; \
	  MAILBOX_TEST_GTK=1 ../../scripts/headless-gui.sh "$$dir/ui.test" -test.run "^$$t$$" || { status=1; break; }; \
	done; \
	rm -f "$$dir/ui.test"; rmdir "$$dir"; exit $$status

vet:
	go vet $(PKG)

fmt:
	@command -v goimports >/dev/null 2>&1 || { \
	  echo "goimports is not installed. Install it with:"; \
	  echo "  go install golang.org/x/tools/cmd/goimports@latest"; \
	  exit 1; \
	}
	goimports -w .

lint: vet
	@command -v golangci-lint >/dev/null 2>&1 || { \
	  echo "golangci-lint is not installed. Install it with:"; \
	  echo "  grm install golangci/golangci-lint"; \
	  exit 1; \
	}
	golangci-lint run

# Every agent session loads AGENTS.md whole, and Codex reads only its first
# 32 KiB: keep it under the limit (AGENTS.universal.md, "AGENTS.md size").
AGENTS_MAX_BYTES ?= 30000
agents-size:
	@size=$$(wc -c < AGENTS.md); \
	if [ "$$size" -gt $(AGENTS_MAX_BYTES) ]; then \
	  echo "AGENTS.md is $$size bytes, over the $(AGENTS_MAX_BYTES)-byte limit: move detail to docs/ (AGENTS.universal.md, \"AGENTS.md size\")"; \
	  exit 1; \
	fi

check: fmt vet build test lint agents-size
	@echo "==> make check: all green"

# --fail keeps an HTTP error page from replacing a convention file.
STANDARDS_URL := https://raw.githubusercontent.com/jsnjack/standards/master
STANDARDS     := AGENTS.universal.md AGENTS.go.md AGENTS.gtk.md .golangci.yml
standards:
	@for f in $(STANDARDS); do \
	  curl -fsSL "$(STANDARDS_URL)/$$f" -o "$$f.tmp" && mv "$$f.tmp" "$$f" || { rm -f "$$f.tmp"; exit 1; }; \
	done

bin/$(BINARY): version
	go build $(LDFLAGS) -o bin/$(BINARY) ./cmd/mailbox
	ln -sf bin/$(BINARY) $(BINARY)

build: bin/$(BINARY)

run: build
	./bin/$(BINARY)

rpm: packaging/mailbox.spec build
	rpmbuild -bb --define "_topdir $(CURDIR)/rpmbuild" \
	    --define "srcdir $(CURDIR)" \
	    --define "appversion $(RPMVERSION)" packaging/mailbox.spec
	@echo "==> RPM(s):"; find rpmbuild/RPMS -name '*.rpm' 2>/dev/null

# release-artifacts builds the stamped binary, a portable binary tarball, and the
# RPM into dist/. The binary links dynamically against system GTK4/WebKit, so the
# tarball still needs those libraries present (the RPM declares them as Requires);
# the tarball is a convenience, the RPM is the real install.
release-artifacts: build rpm
	rm -rf $(DIST)
	mkdir -p $(DIST)/$(RELDIR)
	cp bin/$(BINARY) packaging/com.jsnjack.mailbox.desktop packaging/com.jsnjack.mailbox.svg \
	    LICENSE README.md $(DIST)/$(RELDIR)/
	tar -C $(DIST) -czf $(DIST)/$(RELDIR).tar.gz $(RELDIR)
	rm -rf $(DIST)/$(RELDIR)
	@find rpmbuild/RPMS -name 'mailbox-$(RPMVERSION)-*.rpm' ! -name '*debug*' -exec cp {} $(DIST)/ \;
	@echo "==> release artifacts in $(DIST)/:"; ls -1 $(DIST)

# grm tags the commit that origin's release branch points to, so a release
# from a dirty or unpushed checkout would publish different code.
release-preflight:
	@command -v grm >/dev/null 2>&1 || { echo "grm is not installed. Install it from https://github.com/jsnjack/grm"; exit 1; }
	@test -z "$$(git status --porcelain)" || { echo "Commit your changes before make release."; exit 1; }
	@test "$$(git branch --show-current)" = "$(RELEASE_BRANCH)" || { echo "Switch to $(RELEASE_BRANCH) before make release."; exit 1; }
	@test "$$(git rev-parse HEAD)" = "$$(git ls-remote origin refs/heads/$(RELEASE_BRANCH) | cut -f1)" || { echo "Push this commit to origin/$(RELEASE_BRANCH) before make release."; exit 1; }

# release publishes a GitHub release tagged v<version> (monova) with grm,
# uploading the tarball + RPM. grm gets-or-creates the release (so a re-run
# resumes a partial upload) and authenticates with its configured token
# (`grm set token …`). The second preflight catches files that check
# reformatted or regenerated.
release: release-preflight check
	$(MAKE) release-preflight
	$(MAKE) release-artifacts
	@args=""; for f in $(DIST)/*.tar.gz $(DIST)/*.rpm; do args="$$args -f $$f"; done; \
	  echo "==> grm release jsnjack/$(BINARY)$$args -t v$(RPMVERSION)"; \
	  grm release jsnjack/$(BINARY) $$args -t "v$(RPMVERSION)"
	@echo "==> released v$(RPMVERSION)"

clean:
	rm -rf bin/ rpmbuild/ $(DIST) $(BINARY)

.PHONY: version build run rpm test test-ui vet fmt lint check agents-size standards release release-artifacts release-preflight clean
