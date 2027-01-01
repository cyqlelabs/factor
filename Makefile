BINARY    := factor
MODULE    := github.com/cyqlelabs/factor
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT    := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILDTIME := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS   := -s -w \
	-X $(MODULE)/internal/version.Version=$(VERSION) \
	-X $(MODULE)/internal/version.GitCommit=$(COMMIT) \
	-X $(MODULE)/internal/version.BuildTime=$(BUILDTIME)

# svu derives the next semantic version from the Conventional Commits since the
# last tag; the bump rules live in .svu.yml. Pinned so a new svu release can't
# silently change what CI tags.
SVU ?= go run github.com/caarlos0/svu/v3@v3.4.1

# A Go binary carries no version resource, and the Windows one needs it:
# SignPath's signing policy enforces the product name and version it reads
# there, and Windows Installer compares file versions when it upgrades. The
# object is generated for the one build that links it and removed after, so a
# later `go build` never picks up a stale version. Pinned like svu.
WINRES ?= go run github.com/tc-hib/go-winres@v0.3.3
WINRES_SYSO := cmd/factor/rsrc_windows_amd64.syso

export CGO_ENABLED=0

COVER_MIN := 90

.PHONY: build build-all build-tiny install test test-race e2e cover vet fmt lint check hooks diagrams og site page clean version version-next win-setup test-windows test-windows-race sign-release

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/factor

# Cross-compile the release set. GOAMD64=v1 keeps the amd64 binary running
# on old CPUs without SSE4.2 (e.g. low-resource Puppy Linux boxes).
build-all: clean
	mkdir -p dist
	GOOS=linux  GOARCH=amd64 GOAMD64=v1 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-amd64 ./cmd/factor
	GOOS=linux  GOARCH=386                go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-386 ./cmd/factor
	GOOS=linux  GOARCH=arm64              go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-arm64 ./cmd/factor
	GOOS=linux  GOARCH=arm GOARM=7        go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-armv7 ./cmd/factor
	GOOS=darwin GOARCH=arm64              go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-darwin-arm64 ./cmd/factor
	GOOS=darwin GOARCH=amd64              go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-darwin-amd64 ./cmd/factor
	$(WINRES) simply --arch amd64 --manifest none --out cmd/factor/rsrc \
		--product-name Factor --file-description Factor --original-filename $(BINARY).exe \
		--copyright "Copyright (c) 2026 CyqleLabs" --product-version $(VERSION) --file-version $(VERSION)
	GOOS=windows GOARCH=amd64             go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-windows-amd64.exe ./cmd/factor
	rm -f $(WINRES_SYSO)
	go run ./internal/connections/page/make -out dist/page
	tar -C dist/page --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner --mode=a=r,u+w,a+X -cf - . | gzip -n > dist/factor-page.tar.gz
	rm -rf dist/page

# Smallest binary: no browser suite, and no direct path for outside agents.
build-tiny:
	GOAMD64=v1 go build -trimpath -tags nobrowser,nowebrtc -ldflags "$(LDFLAGS)" -o $(BINARY)-tiny ./cmd/factor

install: build
	install -m 0755 $(BINARY) $(HOME)/.local/bin/$(BINARY)

test:
	go test ./...

# The race detector needs cgo; release builds stay CGO-free.
test-race:
	CGO_ENABLED=1 go test -race ./...

# Phone calls, conversations in a room and agents made by others, with the real
# gateway binary and the real Patter; see test/e2e/main_test.go. Linux only, and outside
# `make check` because the first run installs Patter where Factor has not.
e2e:
	go test -tags e2e -count=1 ./test/e2e

# Statement coverage across every package that has tests, gated at COVER_MIN.
# Test-less packages are listed out explicitly: they contribute nothing to the
# profile, and some Go installs ship without the covdata tool they'd need.
cover:
	go test -coverprofile=coverage.out $$(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./...)
	@go tool cover -func=coverage.out | tail -1
	@total=$$(go tool cover -func=coverage.out | tail -1 | awk '{print $$3}' | tr -d '%'); \
	awk -v t="$$total" -v min="$(COVER_MIN)" 'BEGIN { if (t+0 < min+0) { printf "FAIL: coverage %.1f%% is below the %s%% minimum\n", t, min; exit 1 } printf "coverage %.1f%% meets the %s%% minimum\n", t, min }'

# The Windows gate. CI only ever cross-compiles the Windows target, so until
# these run, ~1000 lines across 12 _windows.go files have never executed. The
# suite runs inside a VirtualBox guest, in its logged-on session — a desktop
# screenshot and a tray icon have nowhere to land in the session ssh gets.
# `make win-setup` provisions the guest and captures the snapshot once;
# `make test-windows` restores that snapshot and runs the suite on it.
win-setup:
	./test/windows/run.sh setup

test-windows:
	./test/windows/run.sh ci

test-windows-race:
	./test/windows/run.sh race

vet:
	go vet ./...

fmt:
	gofmt -w .

lint:
	golangci-lint run

# The README and docs diagrams ship as PNGs, because the GitHub mobile app
# shows a mermaid fence as raw code. Rebuild after editing any docs/assets/*.mmd.
# Needs node; mermaid-cli renders in a Chrome puppeteer finds or downloads, and
# puppeteer.json drops its sandbox, which a distro with user namespaces locked
# down (Ubuntu 23.10+) refuses to start without. Pinned, so a new release can't
# silently redraw every diagram. -s 3 renders at 3x, so the width the markdown
# asks for is the width it is sharp at; the white background is opaque because
# one image serves both GitHub themes, and the theme-aware tricks that would
# avoid it are the ones the mobile app ignores.
MMDC ?= npx -y @mermaid-js/mermaid-cli@11.16.0

diagrams:
	@cd docs/assets && for f in *.mmd; do \
		echo "$$f"; \
		$(MMDC) -c mermaid.json -p puppeteer.json -i "$$f" -o "$${f%.mmd}.png" -b white -s 3 || exit 1; \
	done

# The homepage's social cards ship as PNGs, one per language, rendered from
# site/_tools/og.html. Rebuild after changing the card or the copy it shows
# (hero.t1, hero.t2, og.tag). Needs node, Chrome (CHROME= names another) and
# Noto Sans CJK JP and SC, without which the ja and zh cards still render, in
# whatever face the machine falls back to.
og:
	node site/_tools/og.mjs

# The homepage as GitHub Pages serves it, in _site/: the site plus a copy per
# language at /<lang>/. Preview with: python3 -m http.server -d _site
site:
	node site/_tools/build.mjs

# The page that AI apps' links open, in _page/. It connects through the rendezvous that
# serves it, unless RENDEZVOUS=wss://… names another. A release carries it as
# factor-page.tar.gz, and .github/workflows/live-page.yml holds the one online to that.
page:
	go run ./internal/connections/page/make -out _page $(if $(RENDEZVOUS),-rendezvous $(RENDEZVOUS))

# Point git at the tracked hooks, so every commit lints first.
hooks:
	git config core.hooksPath .githooks

check: vet test-race cover
	@unformatted=$$(gofmt -l .); [ -z "$$unformatted" ] || { echo "$$unformatted" >&2; exit 1; }

# The version this tree builds as (the last tag), and the version CI will tag
# next. Equal output means nothing since the last tag warrants a release.
version:
	@$(SVU) current

# svu bumps on feat and fix alone. A perf commit is a change worth a release
# too, so one landed since the last tag moves the version at least a patch.
version-next:
	@if git log "$$($(SVU) current)..HEAD" --format=%s | grep -qE '^perf(\([^)]*\))?!?:'; then $(SVU) next --always; else $(SVU) next; fi

# Sign a release with the offline release key: fetch its SHA256SUMS, sign it,
# check the signature against the keys this checkout pins in
# internal/upgrade/keys.go — so a signature no build would accept is never
# uploaded — attach it as SHA256SUMS.sig, and publish the release if the
# workflow left it a draft to wait for this (RELEASE_SIGNING=offline). The key
# stays on this machine and the workflow never sees it, which is the point.
# KEY may name two files while rotating keys:
#   make sign-release TAG=v1.2.3 KEY=~/keys/factor-release.key
#   make sign-release TAG=v1.2.3 KEY="old.key new.key"
# The files are kept under .cache/sign-release/<tag> to be looked at, and
# signing is deterministic, so running it again uploads the same signature.
RELEASE_REPO ?= cyqlelabs/factor
SIGNRELEASE  := go run ./internal/upgrade/cmd/signrelease
SIGN_DIR      = .cache/sign-release/$(TAG)

sign-release:
	@[ -n "$(TAG)" ] && [ -n "$(KEY)" ] || { echo "usage: make sign-release TAG=vX.Y.Z KEY=path/to/factor-release.key" >&2; exit 2; }
	mkdir -p "$(SIGN_DIR)"
	gh release download "$(TAG)" --repo "$(RELEASE_REPO)" --pattern SHA256SUMS --dir "$(SIGN_DIR)" --clobber
	$(SIGNRELEASE) sign $(foreach k,$(KEY),-key $(k)) -tag "$(TAG)" "$(SIGN_DIR)/SHA256SUMS"
	$(SIGNRELEASE) verify -tag "$(TAG)" "$(SIGN_DIR)/SHA256SUMS"
	gh release upload "$(TAG)" --repo "$(RELEASE_REPO)" --clobber "$(SIGN_DIR)/SHA256SUMS.sig"
	gh release edit "$(TAG)" --repo "$(RELEASE_REPO)" --draft=false

clean:
	rm -rf dist $(BINARY) $(BINARY)-tiny $(WINRES_SYSO)
