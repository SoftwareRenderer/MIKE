# MIKE: Integrated Kanban Environment

# The version stamped into a binary (`/api/version`) and used in a package filename. Its source is a
# git tag: `git tag v1.2.3 && make package`. With no tag `git describe` answers a commit hash, which
# is not a dotted number, so packages fall back to 0.0.0; `make package VERSION=v1.2.3` overrides.
VERSION  ?= dev
GIT_VER  := $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^V/v/')
ifeq ($(VERSION),dev)
VERSION  := $(or $(GIT_VER),dev)
endif
LDFLAGS  := -X mike/backend/server.Version=$(VERSION)

# A build someone other than the developer runs: reads no frontend directory and refuses
# --frontend-dist / MIKE_FRONTEND_DIST. `make check-release` keeps this variant compiled.
RELEASE_TAGS := release

# ---------------------------------------------------------------------------
# Build
# ---------------------------------------------------------------------------

.PHONY: build
build: frontend ## Build binary with version injected + frontend
	go build -trimpath -ldflags "$(LDFLAGS)" -o mike .

.PHONY: frontend
frontend: ## Build frontend (Vite)
	cd frontend && npm run build
	@# Vite empties the output directory; one file must stay inside it, or `go:embed` matches nothing.
	@touch frontend/dist/.gitkeep

# The sandbox-bridge is a second binary: static, linux-only, and it runs INSIDE every
# sandbox container. It is committed at sandbox/sandbox-bridge, so an artifact that was not
# rebuilt after an edit is an edit that never runs — silently, because the server and the
# sandbox both start fine and only the bridge behaves older.
#
# `make bridge` records what it built from; `make bridge-check` refuses a binary whose
# sources have moved. The stamp hashes the bridge's inputs (module sources plus
# go.mod/go.sum), not the artifact: a toolchain upgrade changes every byte of the binary
# while changing none of those, and a check that reports a false failure gets ignored.
# Stamp logic + its test: scripts/bridge-stamp.sh, scripts/bridge-stamp_test.sh.
BRIDGE_BIN   := sandbox/sandbox-bridge
BRIDGE_STAMP := $(BRIDGE_BIN).srcs

.PHONY: bridge
bridge: ## Build the sandbox-bridge binary committed at sandbox/sandbox-bridge
	CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o $(BRIDGE_BIN) ./pkg/bridge/agent
	@scripts/bridge-stamp.sh record $(BRIDGE_STAMP)

.PHONY: bridge-check
bridge-check: ## Fail if sandbox/sandbox-bridge was not built from this tree's sources
	@scripts/bridge-stamp.sh check $(BRIDGE_STAMP)

IMAGE_ENGINE ?= $(shell command -v docker >/dev/null 2>&1 && echo docker || echo podman)
IMAGE_TAG    ?= getmike/mike:local
IMAGE_ARGS   = --build-arg VERSION=$(VERSION) $(if $(GVISOR_RELEASE),--build-arg GVISOR_RELEASE=$(GVISOR_RELEASE),)

.PHONY: image
image: ## Build the application image, stamped docker-<version>
	$(IMAGE_ENGINE) build -t $(IMAGE_TAG) $(IMAGE_ARGS) -f Dockerfile .

# ---------------------------------------------------------------------------
# Scope
# ---------------------------------------------------------------------------

# The package scope every Go command here uses. The trailing `.` is load-bearing: the root package
# holds main.go and the startup-config tests, and `./backend/... ./pkg/...` skipped them while
# `make test` still printed green. `./...` is never used - it fails at HEAD on the pulled artifacts
# under extensions/, which are not this tree.
GO_SCOPE := ./backend/... ./pkg/... .

# The packages holding a .go file this working tree changed, as `go test` takes them. The logic is
# in a script because make ends `$(shell` at the first parenthesis and reads `$|` as a variable.
GO_TOUCHED := $(shell bash scripts/touched-packages.sh)

# The frontend source files this working tree changed are found by git itself: `make test-frontend-diff`
# asks `bun test --changed` for them, and Bun walks the import graph from that list.

# The static half's scope: GO_SCOPE plus the two script mains. `scripts/` is Go this repo owns and
# nobody else checks — it is outside GO_SCOPE, so a dead declaration there survived every gate until
# one run over ./scripts/... reported three of them. Tests are not run over it, because archgate and
# the parity checker have their own targets (test-archgate, test-i18n-parity), and deadcode has its
# own roots in scripts/deadcode-check.sh.
LINT_SCOPE := $(GO_SCOPE) ./scripts/...

# Every Go file this repo owns, and only those. Not `.`: that also walks extensions/ (a pulled
# artifact from another module) and node_modules/, and would recurse into backend/ and pkg/ and
# report each violation twice.
# The root package is listed file by file: `.` would walk extensions/ (pulled artifacts that do not
# format) and frontend/. Every file in it belongs here — a root file left out drifts while this step prints clean.
GOFMT_DIRS := backend pkg scripts $(wildcard *.go)

# ---------------------------------------------------------------------------
# Test
# ---------------------------------------------------------------------------

.PHONY: test
test: test-go test-frontend ## Run all tests (Go unit + frontend unit)

# `-parallel 4`. The concurrency is not what the flag buys — packages overlap, so the suite takes 43 s
# at 4 and 41 s at 8. Nothing is known to fail at 8: the test this number was pinned for,
# `backend/stream`'s `TestAConnectionThatMissedFramesIsEndedSoTheClientResyncs`, was racing the
# server's read loop rather than running out of CPU (`docs/testing.md → Go unit test environment`).
# Raising it is a measurement, not this comment.
.PHONY: test-go
test-go: ## Run Go unit tests (parallel; the gate)
	go test $(GO_SCOPE) -count=1 -parallel 4

# The iteration lane: only the touched packages, and `go test`'s result cache left ON, which is the
# whole saving. `test-go` remains the gate: this runs no dependent of a changed package, so the build
# of the full scope is what catches a signature change that breaks one.
.PHONY: test-diff
test-diff: ## Go tests for the packages this working tree touched (cached)
	@go build $(GO_SCOPE)
	@pkgs='$(GO_TOUCHED)'; \
	if [ -z "$$pkgs" ]; then echo "test-diff: no changed .go files under $(GO_SCOPE)"; \
	else echo "==> go test $$pkgs"; go test -parallel 4 $$pkgs; fi

# The iteration lane: the unit files affected by what this working tree changed. `bun test --changed`
# walks the import graph from git's list of changed files, so a change to something many files import
# widens back toward the suite. `test-frontend` stays the gate, and `make check` remains the only claim.
#
# The lane's files are named to it explicitly, and that is not redundant: `--changed` filters the files
# Bun's own discovery found, and discovery wants `.test`/`.spec` names, so without the list it selects
# nothing and reports a green run over zero tests. Passing the list makes an empty selection mean
# "nothing imports what you changed", which is the answer it is supposed to be able to give.
.PHONY: test-frontend-diff
test-frontend-diff: ## bun test files that import a frontend file this working tree touched
	@echo "==> bun test --changed=HEAD"
	@cd frontend && BUN=$(BUN) bash scripts/run-unit.sh --changed=HEAD

# The unit lane: the 406 `*.unit.*` files under `src/`, run by `bun test`. The command lives in
# `frontend/scripts/run-unit.sh` — its flags, why each one is load-bearing, and the file list — so this
# gate and `npm test` cannot drift apart. The files import from `'vitest'`, which Bun resolves itself; the
# rule that keeps the lane's source free of a runner's own API, and what measures it, is in
# `docs/testing.md → The frontend unit suite`.
BUN ?= bun

# What each frontend gate enforces is in the doc that owns it: docs/markup-sanitizing.md (the HTML
# sinks, the class-adoption gate), docs/i18n.md (the surface count, the catalogue), docs/testing.md (the
# component fetch count, the colour literals, the test-only export seam, the duplicated-CSS count, the
# turn-ownership register, and the copy-literal gate that keeps a test from quoting `en.ts`).
.PHONY: test-frontend
test-frontend: ## Run frontend unit tests + the gates (~60s: bun test 33, one type-check 8, the other gates 18)
	@cd frontend && BUN=$(BUN) bash scripts/run-unit.sh && npm run check:i18n && npm run check:i18n-surface-test && npm run check:i18n-surface && npm run check:sinks-test && npm run check:sinks && npm run check:css-surface-test && npm run check:css-surface && npm run check:copy-test && npm run check:copy
	@echo "==> knip (unused files, exports, types, duplicates, dependencies)"
	@# A configuration hint never changes knip's exit code, so dead `knip.json` entry has to be read
	@# out of its output: an `ignore` pattern matching nothing stops nothing from being analyzed, and a
	@# stale `ignoreDependencies` entry hides a dependency knip already resolves. Both are reported so
	@# a reader deletes them, and the run fails until they are gone. Tag hints stay off: an ignored test
	@# file counts as a user, so every legitimate seam tag reads to knip as unused, and
	@# check:dead-surface is the authority on the tag (docs/testing.md).
	@out=$$(cd frontend && npm run --silent check:dead 2>&1); rc=$$?; \
	hints=$$(printf '%s\n' "$$out" | grep -E 'Remove from knip\.json|Remove redundant pattern' || true); \
	printf '%s\n' "$$out" | grep -vE '^npm notice' || true; \
	if [ -n "$$hints" ]; then \
		echo "knip.json holds an entry knip no longer needs — delete the ones it names:"; \
		printf '%s\n' "$$hints" | sed 's/^/    /'; exit 1; \
	fi; \
	if [ $$rc -ne 0 ]; then exit $$rc; fi
	@echo "==> dead surface (an untagged test-only export; the duplicated-CSS count)"
	cd frontend && npm run check:dead-surface-test && npm run check:dead-surface
	@echo "==> type-check (svelte-check with noUnusedLocals + noUnusedParameters)"
	cd frontend && npm run check:types
	@echo "==> component fetches (the API layer owns the network)"
	cd frontend && npm run check:fetch
	@echo "==> colour literals (the palette in src/app.css owns every colour)"
	cd frontend && npm run check:colors
	@echo "==> e2e turn ownership (a spec that starts a turn owns the project it starts it on)"
	cd frontend && npm run check:e2e-ownership-test && npm run check:e2e-ownership

# The browser lane needs three things global-setup cannot supply: a BUILT frontend (setup serves
# frontend/dist from disk and never builds it, so an unbuilt change reads green), an encryption key (the
# test servers inherit this shell), and free ports 3000/3001/9999. A run kills any dev server and leaves
# nothing behind: restart the dev server with `make run` afterwards. `SPECS=` narrows the run
# (`make test-e2e SPECS=chat-messages`), which is the loop worth having — setup plus teardown is ~4 s.
.PHONY: test-e2e
test-e2e: ## Playwright suite against the mock LLM (builds the frontend first)
	@test -n "$$MIKE_ENCRYPTION_KEY" || { echo 'test-e2e: export MIKE_ENCRYPTION_KEY first — the test servers inherit it'; exit 1; }
	@$(MAKE) --no-print-directory frontend
	cd frontend && npx playwright test $(SPECS)

# Playwright's own `--only-changed` selects the spec files git says moved, which for this suite means
# `frontend/tests/e2e/*`: a spec has no import edge to the `src/` file it drives, so a source change
# selects nothing and the full run is the claim for it.
.PHONY: test-e2e-diff
test-e2e-diff: ## Playwright specs this working tree touched (--only-changed)
	@test -n "$$MIKE_ENCRYPTION_KEY" || { echo 'test-e2e-diff: export MIKE_ENCRYPTION_KEY first — the test servers inherit it'; exit 1; }
	@$(MAKE) --no-print-directory frontend
	cd frontend && npx playwright test --only-changed

# Whether this host can run a gVisor container at all, which a broken podman storage makes expensive
# to ask by hand. Where it fails, the tests that need a container skip with that reason rather than
# fail (docs/testing.md → Go unit test environment).
.PHONY: sandbox-probe
sandbox-probe: ## Ask whether a gVisor container can start on this host
	@go run ./scripts/sandboxprobe

# Deliberately not part of `check`: it pulls a builder image and then runs builds inside a container,
# which is minutes of work for a question only the operator's host can answer. docs/adr/ holds what the
# answer is for.
.PHONY: build-probe
build-probe: ## Ask whether a gVisor container can build an image (the nested-builder ladder)
	@go run ./scripts/sandboxprobe --build

# A locale pack fails silently in both directions, so neither failure shows up in the UI: a
# missing message key falls back to English per key (a pack missing 300 keys still looks
# translated), and a prompt overlay that renames a placeholder or drops a {{if}} only fails when
# the executor renders that prompt inside a task. Both are measured instead.
.PHONY: i18n-parity
i18n-parity: ## Check a locale pack against the English contract (make i18n-parity PACK=../MIKE-extensions/i18n/fr)
	go run ./scripts/i18nparity $(if $(PACK),--pack $(PACK),) $(if $(STRICT),--strict,)

# Structural debt, measured rather than argued about: HTTP decisions outside the transport packages,
# environment reads below startup, hand-written keyed lock tables, routes registered without a
# method, a route no caller reaches, a state write on a cancellable GET, the app-stream event
# vocabulary, and the shape of the executor's split: who may build it, what a collaborator may hold,
# how long a function may get.
# Every rule runs against a frozen baseline, so the count only shrinks and a repaired violation must be
# shrunk out of the register. scripts/archgate holds the reasons, the commands that re-measure them, and
# the derivations that turned out to be wrong.
.PHONY: archgate
archgate: ## Report structural debt against its frozen baselines (~0.2s)
	@go run ./scripts/archgate $(if $(RULE),--rule $(RULE),) $(if $(UPDATE),-update,)

.PHONY: test-archgate
test-archgate: ## Test the structural gate itself, both directions (~0.2s)
	@go test ./scripts/archgate/ -count=1

# The dead-code gate has three passes, and the third one is text-matched rather than graph-walked:
# an exported const, var or field nobody outside its own file names. A text matcher fails silently by
# matching nothing, so scripts/deadcode-check_test.sh plants each shape and asserts the count it must
# produce, in both directions, the way scripts/archgate/archgate_test.go pins the rules.
.PHONY: test-deadcode
test-deadcode: ## Test the dead-code gate's three passes, both directions (~10s)
	@bash scripts/deadcode-check_test.sh

.PHONY: test-i18n-parity
test-i18n-parity: ## Run the i18n parity checker's own tests (~0.2s)
	go test ./scripts/i18nparity/ -count=1

# The performance lane: the request path, the stream fan-out and the file watcher, measured against the
# numbers frozen in scripts/perfprobe/baseline.json. It is archgate's ratchet applied to cost instead of
# shape: a scenario that got slower, or that allocates more, fails the run. A baseline belongs to the
# machine and the board that produced it, so the machine that runs this gate is the one that freezes it.
# A board is a live thing — the server writes the data directory the lane reads — so a run is graded only
# against the board the baseline was frozen from, by digest. DATA_DIR extracts a fresh fixture from a
# data directory holding kanban.db, which is what `perf-update` is for; plain `perf` re-measures the
# fixture already in PERF_OUT (docs/performance.md).
PERF_OUT ?= /tmp/mike-perf

.PHONY: perf
perf: ## Measure the server against its frozen performance baseline
	@go run ./scripts/perfprobe --out $(PERF_OUT) $(if $(DATA_DIR),--fixture-from $(DATA_DIR),$(if $(wildcard $(PERF_OUT)/fixture.jsonl),--fixture $(PERF_OUT)/fixture.jsonl,)) $(if $(BENCH),--bench $(BENCH),) $(if $(COUNT),--count $(COUNT),)

.PHONY: perf-update
perf-update: ## Freeze the current numbers as the performance baseline
	@go run ./scripts/perfprobe --out $(PERF_OUT) --update $(if $(DATA_DIR),--fixture-from $(DATA_DIR),$(if $(wildcard $(PERF_OUT)/fixture.jsonl),--fixture $(PERF_OUT)/fixture.jsonl,)) $(if $(BENCH),--bench $(BENCH),) $(if $(COUNT),--count $(COUNT),)

.PHONY: perf-profile
perf-profile: ## Write pprof files for the lane into /tmp/mike-perf (PROFILE=cpu|mem|alloc|all)
	@go run ./scripts/perfprobe --out $(PERF_OUT) --profile $(or $(PROFILE),cpu) $(if $(BENCH),--bench $(BENCH),) $(if $(DATA_DIR),--fixture-from $(DATA_DIR),)
	@echo 'profiles in /tmp/mike-perf — read one with: go tool pprof -top /tmp/mike-perf/<file>.out'

.PHONY: test-perfprobe
test-perfprobe: ## Test the performance gate's own parsing and thresholds (~0.2s)
	@go test ./scripts/perfprobe/ -count=1

# Documentation has the same failure mode as code: a pointer that names a heading the last trim
# deleted, an environment variable that was renamed, a line number that now points at a blank
# line. scripts/docs-check.py measures that rather than arguing about it, and its register
# (scripts/docscheck/baseline.json) is a ceiling like archgate's baselines — `make docs-check
# UPDATE=1` re-freezes it, and only on purpose.
.PHONY: docs-check
docs-check: ## Check the docs: pointers, indexes, line refs, env table, ADR shape, ratchet (~0.2s)
	@python3 scripts/docs-check.py $(if $(UPDATE),--update,)

.PHONY: test-docs-check
test-docs-check: ## Test the documentation gate itself, both directions (~0.2s)
	@python3 scripts/docs-check_test.py

# The published extension index pins a commit, and an install materializes the whole extension directory
# from it, so a pin that stops naming the current content ships bytes no curator vetted - silently,
# because the registry text still looks self-consistent. scripts/gen-registry_test.py builds a throwaway
# extensions repo and runs the generator's two promises each way: kept, and broken on purpose.
.PHONY: test-gen-registry
test-gen-registry: ## Test that a registry pin cannot go stale, both directions (~0.5s)
	@python3 scripts/gen-registry_test.py

# No gate builds the application image, and the entrypoint's one destructive step is plain shell:
# podman refuses every command while /run holds an older boot's cached boot ID, so the sweep has to
# run before the storage probe and stop at the right bounds. The cases that mount /run skip with a
# reason where no user namespace is available.
.PHONY: test-podman-state
test-podman-state: ## Test the entrypoint's sweep of podman's transient state (~0.1s)
	@bash scripts/docker-podman-state_test.sh

# ---------------------------------------------------------------------------
# Quality gate
# ---------------------------------------------------------------------------

# AGENTS.md tells every agent to run gofmt, scoped go vet, staticcheck and deadcode - and nothing in
# the repo ran any of them. This target is the gate; `make check` is what "done" means.
#
# Order is cost, cheapest first. None of these may skip: scripts/lint-tools.sh turns a missing linter
# into an error carrying its install command, because a gate that passes an unrun check is the same
# false "done" with better formatting.
.PHONY: lint
lint: ## gofmt + scoped vet + go fix + staticcheck (all checks) + the three dead-code passes
	@echo "==> gofmt"
	@# stderr is folded in on purpose: gofmt reports an unreadable path on stderr and exits non-zero,
	@# while the list on stdout stays empty — so a deleted or renamed entry used to leave this step
	@# printing nothing and passing, with that path unchecked. Anything gofmt prints is a failure.
	@unformatted=$$(gofmt -l $(GOFMT_DIRS) 2>&1); \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt reported:"; echo "$$unformatted" | sed 's/^/    /'; \
		echo "    fix with: gofmt -w <the paths listed> (a path it cannot read is a GOFMT_DIRS entry that no longer exists)"; \
		exit 1; \
	fi
	@echo "==> go vet"
	@go vet $(LINT_SCOPE)
	@echo "==> go fix -diff (the tree stays on the current idioms)"
	@# The official fix tool, not a hand-picked subset of its fixers — `go tool fix help` names them.
	@# Its patch's per-file ORDER varies between runs; whether it is EMPTY does not, so this step is
	@# pass/fail and the patch is read only after it goes red. The release variant is asked separately:
	@# a file behind `//go:build release` is invisible to a default-tag scan, and that variant ships.
	@out=$$( { go fix -diff $(LINT_SCOPE); go fix -tags release -diff ./backend/startup/ .; } 2>/dev/null ); \
	if [ -n "$$out" ]; then \
		printf '%s\n' "$$out" | head -60; \
		echo "    fix with: go fix $(LINT_SCOPE) — and again until it reports nothing, since it applies in rounds"; \
		exit 1; \
	fi
	@echo "==> staticcheck -checks=all"
	@$$(scripts/lint-tools.sh path staticcheck) -checks=all $(LINT_SCOPE)
	@echo "==> dead code (the call graph, the never-called method, the over-broad exported name)"
	@scripts/deadcode-check.sh

.PHONY: check-release
check-release: ## Compile and test the -tags release variant that make package ships (~5s)
	@# Nothing else here compiles a `-tags` variant, so without this step the release build rots.
	@echo "==> go build -tags $(RELEASE_TAGS)"
	@go build -tags $(RELEASE_TAGS) -trimpath -o /dev/null .
	@echo "==> go vet -tags $(RELEASE_TAGS)"
	@go vet -tags $(RELEASE_TAGS) ./backend/startup/ .
	@echo "==> go test -tags $(RELEASE_TAGS) ./backend/startup/"
	@go test -tags $(RELEASE_TAGS) ./backend/startup/ -count=1

.PHONY: check
check: ## THE GATE: lint + archgate + docs-check + bridge-check + build + sandbox probe + Go tests + frontend gates
	@$(MAKE) --no-print-directory lint
	@echo "==> test-deadcode (a text matcher that stops matching reads as clean)"
	@$(MAKE) --no-print-directory test-deadcode
	@echo "==> archgate (structural debt against its baselines)"
	@$(MAKE) --no-print-directory archgate
	@$(MAKE) --no-print-directory test-archgate
	@echo "==> docs-check (a dead pointer is a rule nobody can follow)"
	@$(MAKE) --no-print-directory docs-check
	@$(MAKE) --no-print-directory test-docs-check
	@echo "==> test-gen-registry (a stale pin installs bytes nobody vetted)"
	@$(MAKE) --no-print-directory test-gen-registry
	@echo "==> test-podman-state (a /run from an older boot makes podman refuse everything)"
	@$(MAKE) --no-print-directory test-podman-state
	@echo "==> test-perfprobe (a performance gate whose parser drops a column grades nothing)"
	@$(MAKE) --no-print-directory test-perfprobe
	@echo "==> bridge-check (a stale sandbox-bridge is an edit that never runs)"
	@$(MAKE) --no-print-directory bridge-check
	@echo "==> build"
	@go build -trimpath -o mike .
	@$(MAKE) --no-print-directory check-release
	@echo "==> sandbox probe (can a gVisor container start on this host?)"
	@$(MAKE) --no-print-directory sandbox-probe || echo "  ^ sandbox is not fully supported here: the tests that start a container skip with this reason instead of failing"
	@echo "==> go test"
	@$(MAKE) --no-print-directory test-go
	@echo "==> frontend unit tests + gates (the type-check runs there, once, strict)"
	@$(MAKE) --no-print-directory test-frontend
	@echo ""
	@echo "make check: all gates green"

# The packages that own the detached goroutines and the executor's lock discipline - the executor,
# the stream manager and the sandbox/terminal layers run ~120 of them between them. A -race sweep of
# every package is ~4min and would not get run, so this is where races have hidden. AGENTS.md:
# "A green ./backend/exec/ is not proof" - the executor's locking bugs surface only under -race in
# ./backend/server/, so both are here. `-parallel 4` because the race detector multiplies the work per
# test, and the sandbox packages need a working podman + runsc on top of it. `./backend/llama/` is here
# because its silence-deadline test is a race test: repetition in the gate proves nothing the detector
# does not prove in one pass. `./backend/auth/` is here because one pairing code paying for exactly one
# registration is an invariant across ceremonies that run at the same moment, and its suite is a third of
# a second. `./backend/lsp/` is here because its per-workspace writer goroutines and its two retirement
# timers (the manager's idle hold, the handler's detached-entry reap) are reached from callbacks that take
# the same locks the editor's sockets do.
RACE_PKGS := ./backend/git/ ./backend/exec/ ./backend/server/ ./backend/stream/ ./backend/api/ ./backend/llama/ ./backend/mcp/ ./backend/auth/ ./pkg/logging/ ./backend/lsp/

.PHONY: check-race
check-race: ## -race over the executor/stream/terminal layers (~5min) — required for any concurrency change
	@echo "==> go test -race $(RACE_PKGS)"
	@go test -race $(RACE_PKGS) -count=1 -parallel 4

# ---------------------------------------------------------------------------
# Dev
# ---------------------------------------------------------------------------

# Dev defaults for `make run` — exporting your own vars overrides these.
# (MIKE_ENCRYPTION_KEY must match the key that encrypted values in
# data/kanban.db if you need stored secrets to decrypt.)
MIKE_ENCRYPTION_KEY ?= dev-local-key

.PHONY: run
run: ## Start dev server (background, https on the local CA, dev defaults; the first boot prints a pairing code)
	MIKE_ENCRYPTION_KEY=$(MIKE_ENCRYPTION_KEY) ./mike &

.PHONY: reset-passkeys
reset-passkeys: ## Delete every registered passkey and every session in ./data (stop the server first)
	@test -n "$(wildcard data/kanban.db)" || { echo 'reset-passkeys: no data/kanban.db here — run it from the install directory, or set MIKE_DATA_DIR'; exit 1; }
	@$(MAKE) --no-print-directory build
	MIKE_ENCRYPTION_KEY=$(MIKE_ENCRYPTION_KEY) ./mike --reset-passkeys

.PHONY: stop
stop: ## Stop dev server (exact process name; -f would match any path containing */mike)
	pkill -x mike

# ---------------------------------------------------------------------------
# Clean
# ---------------------------------------------------------------------------

.PHONY: clean
clean: ## Remove build artifacts
	rm -f mike
	rm -rf frontend/dist
	rm -rf dist
	@# Recreated: `go:embed` of the SPA needs one file inside frontend/dist.
	@mkdir -p frontend/dist && touch frontend/dist/.gitkeep
	rm -f data/kanban.trace data/kanban.trace.old

# ---------------------------------------------------------------------------
# Release
# ---------------------------------------------------------------------------

# The version a package filename carries: a dotted number from VERSION, else 0.0.0 — a commit hash is
# not a name for a download.
pkg_version = $(shell printf '%s' '$(VERSION)' | grep -Eq '^[Vv]?[0-9]+(\.[0-9]+)*$$' && printf '%s' '$(VERSION)' | tr -d 'Vv' || printf 0.0.0)
PKG_VERSION ?= $(call pkg_version)

# The sandbox needs Linux, podman and gVisor, so these are the only two targets.
PACKAGE_TARGETS := linux/amd64 linux/arm64

.PHONY: release
release: ## Build release binary with git tag as version (set VERSION=vX.Y.Z)
	@echo "Building version $(VERSION) (release: no frontend directory)"
	cd frontend && npm run build
	go build -tags $(RELEASE_TAGS) -trimpath -ldflags "$(LDFLAGS)" -o mike .

.PHONY: package
package: frontend ## Build dist/mike-server-<version>-<os>-<arch>.tar.gz for every target + sha256sum.txt
	@VERSION=$(PKG_VERSION) RELEASE_TAGS=$(RELEASE_TAGS) scripts/package-release.sh $(PACKAGE_TARGETS)

.PHONY: package-amd64
package-amd64: frontend ## Package linux/amd64 only
	@VERSION=$(PKG_VERSION) RELEASE_TAGS=$(RELEASE_TAGS) scripts/package-release.sh linux/amd64

# ---------------------------------------------------------------------------
# Help
# ---------------------------------------------------------------------------

.PHONY: help
help: ## Show this help
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'
