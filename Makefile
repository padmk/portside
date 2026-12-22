VERSION ?= $(shell git describe --tags --dirty 2>/dev/null || echo 0.1.0-dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
PREFIX  ?= $(HOME)/.local

.PHONY: build ui check-ui go install dev-daemon dev-open dev-ui check test e2e lint pure accept mutants hooks notices clean snapshot app app-install

## build: dashboard + binary in ./bin/portside (the dashboard must exist before Go embeds it)
build: ui
	$(MAKE) go

ui:
	pnpm --dir web install --frozen-lockfile
	$(MAKE) check-ui

## check-ui: dashboard regression tests and production build
check-ui:
	node --test web/scripts/*.test.ts
	pnpm --dir web build

go:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/portside ./cmd/portside

## install: copy the binary to $(PREFIX)/bin
install: build
	install -d $(PREFIX)/bin
	install -m 0755 bin/portside $(PREFIX)/bin/portside

DEV_DIR := $(CURDIR)/.dev

## dev-daemon: isolated daemon on :7980 (config and state in .dev/) for the Vite dev server
dev-daemon: go
	@mkdir -p $(DEV_DIR)
	@[ -f $(DEV_DIR)/portside.toml ] || printf 'root = "~/dev"\nport = 7980\nrestore = false\n' > $(DEV_DIR)/portside.toml
	@rm -f $(DEV_DIR)/state/stopped # an explicit start ends a deliberate stop
	PORTSIDE_CONFIG=$(DEV_DIR)/portside.toml PORTSIDE_STATE_DIR=$(DEV_DIR)/state \
	PORTSIDE_DEV_ORIGIN=5173 ./bin/portside daemon

## dev-open: sign the browser in to the dev daemon; the session also works for Vite at the same host
dev-open:
	PORTSIDE_CONFIG=$(DEV_DIR)/portside.toml PORTSIDE_STATE_DIR=$(DEV_DIR)/state ./bin/portside open
	@echo "Vite: http://$$(cat $(DEV_DIR)/state/dashboard-host):5173"

## dev-ui: Vite with hot reload, proxying /api to the daemon
dev-ui:
	pnpm --dir web dev

## check: vet, the linters, the tests, the dashboard build and the license notices
check: lint
	go vet ./...
	$(MAKE) test
	$(MAKE) check-ui
	go run ./scripts/notices -check
	go run ./scripts/tuithemes -check

# The loop and the two checkers are pure and
# single-threaded (but for the checkers' workers): the race detector finds
# nothing there and makes the checkers about ten times slower, so they run
# without it, after the other packages, one package at a time to bound
# their memory.
EXPLORER_PKGS := ./internal/supervisor/loop/... ./internal/shim/explore

# The supervisor's parallel tests mostly wait on real processes, restart
# backoffs and deadlines, not the CPU, so they run more at once than a
# small CI runner has processors (go test's default -parallel).
TEST_PARALLEL ?= 8

## test: the Go tests, with the race detector except for the pure cores and their checkers
test:
	go test -race -parallel $(TEST_PARALLEL) $$(go list ./... | grep -v -e '/internal/supervisor/loop' -e '/internal/shim/explore$$')
	go test -p 1 $(EXPLORER_PKGS)

## e2e: isolated real daemon, shim and server processes, also covered by make test
e2e:
	go test -race -count=1 -timeout=5m ./internal/daemon

# The linters come from tools/go.mod, built with this module's toolchain.
LINT_BIN := $(CURDIR)/bin/golangci-lint
CHECK_BIN := $(CURDIR)/bin/lintcheck
# noctx and contextcheck report only code changed since LINT_BASE.
LINT_BASE ?= $(shell git merge-base HEAD origin/main 2>/dev/null || echo HEAD)
# LINT_PKGS narrows the run to some packages and LINT_WARN=0 leaves out the
# warnings (the pre-commit hook sets both).
LINT_PKGS ?= ./...
LINT_WARN ?= 1

$(LINT_BIN): tools/go.mod tools/go.sum
	cd tools && GOOS= GOARCH= go build -o $(LINT_BIN) github.com/golangci/golangci-lint/v2/cmd/golangci-lint

$(CHECK_BIN): tools/go.mod tools/go.sum $(wildcard tools/lintcheck/*.go)
	cd tools && GOOS= GOARCH= go build -o $(CHECK_BIN) ./lintcheck

## lint: the project's analyzers and their tests, go vet with them, then golangci-lint (.golangci.yml); funlen and gocognit only warn
lint: $(LINT_BIN) $(CHECK_BIN)
	cd tools && GOOS= GOARCH= go test ./lintcheck/
	go vet -vettool=$(CHECK_BIN) $(LINT_PKGS)
	$(LINT_BIN) run -D noctx,contextcheck $(LINT_PKGS)
	$(LINT_BIN) run --enable-only noctx,contextcheck --new-from-rev=$(LINT_BASE) $(LINT_PKGS)
	@if [ "$(LINT_WARN)" != 0 ]; then $(LINT_BIN) run --enable-only funlen,gocognit --issues-exit-code=0 $(LINT_PKGS); fi

# The packages held to the pure-core import rule (tools/lintcheck/coreimports.go).
PURE_PKGS := ./internal/shim/core ./internal/supervisor/runview ./internal/supervisor/loop

## pure: the pure cores import nothing beyond what coreimports allows (no time, no config, no I/O); seconds
pure: $(CHECK_BIN)
	go vet -vettool=$(CHECK_BIN) -coreimports $(PURE_PKGS)

# RUN narrows the race tests of accept to a go test -run pattern. MUTANTS
# narrows the mutants to those whose name contains it. accept runs the
# mutants when MUTANTS is given (MUTANTS= for all of them) or when the
# loop's directory changed, and the dashboard build and the app when web/
# or macos/ changed, each against the merge base with CHANGE_BASE.
RUN ?=
CHANGE_BASE ?= origin/main
LOOP_DIR := internal/supervisor/loop

## accept: the checks for one change while it is written: pure, go vet, the loop's tests, the supervisor's and server's race tests (RUN=), the mutants when the loop changed or MUTANTS= is given, the dashboard and the app when web/ or macos/ changed
accept: pure
	go vet ./...
	go test -p 1 ./$(LOOP_DIR)/...
	go test -race -parallel $(TEST_PARALLEL) $(if $(RUN),-run '$(RUN)') ./internal/supervisor/ ./internal/supervisor/host/ ./internal/server/
ifneq ($(origin MUTANTS),undefined)
	$(MAKE) --no-print-directory mutants MUTANTS='$(MUTANTS)'
else
	@if scripts/changed-since.sh $(CHANGE_BASE) $(LOOP_DIR); then \
		echo "accept: $(LOOP_DIR) changed since $(CHANGE_BASE): every mutant runs"; $(MAKE) --no-print-directory mutants; \
	else echo "accept: $(LOOP_DIR) unchanged since $(CHANGE_BASE): mutants skipped"; fi
endif
	@if scripts/changed-since.sh $(CHANGE_BASE) web macos; then \
		echo "accept: web/ or macos/ changed since $(CHANGE_BASE): dashboard build and app"; \
		$(MAKE) --no-print-directory check-ui && $(MAKE) --no-print-directory app; \
	else echo "accept: web/ and macos/ unchanged since $(CHANGE_BASE): dashboard build and app skipped"; fi

## mutants: plant the loop's mutants in parallel and require each one found, but the allowed survivors (MUTANTS= narrows by name, LOOP_MUTANT_WORKERS= sets the workers)
mutants:
	LOOP_MUTANTS=1 LOOP_MUTANT='$(MUTANTS)' go test ./$(LOOP_DIR)/check/ -run '^TestMutants$$' -count=1 -timeout 90m

## hooks: run .githooks/pre-commit before every commit in this clone
hooks:
	git config core.hooksPath .githooks

## notices: regenerate THIRD_PARTY_NOTICES.txt from the Go modules, web/node_modules and theme credits
notices:
	go run ./scripts/notices

## snapshot: local release archives in ./dist (needs goreleaser)
snapshot:
	goreleaser release --snapshot --clean

## app: macOS menu bar app in dist/macos/Portside.app
app:
	scripts/build-macos-app.sh

## app-install: build and install /Applications/Portside.app (old copy goes to the Trash); a running copy is quit and reopened, a running daemon restarted
app-install: app
	@running=0; if pgrep -qf /Applications/Portside.app/Contents/MacOS/; then running=1; osascript -e 'quit app "Portside"' >/dev/null; sleep 1; fi; \
	if [ -e /Applications/Portside.app ]; then osascript -e 'tell application "Finder" to delete POSIX file "/Applications/Portside.app"' >/dev/null; fi; \
	ditto dist/macos/Portside.app /Applications/Portside.app; \
	echo "Installed /Applications/Portside.app"; \
	cli=/Applications/Portside.app/Contents/Helpers/portside; \
	if "$$cli" daemon status >/dev/null 2>&1; then "$$cli" daemon restart; fi; \
	if [ $$running = 1 ]; then open /Applications/Portside.app; fi
