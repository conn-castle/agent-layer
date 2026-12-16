ROOT_DIR := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))
empty :=
space := $(empty) $(empty)
# Make splits SHELL on unescaped spaces, so escape any in the repository path.
SHELL := $(subst $(space),\ ,$(ROOT_DIR))/scripts/make-shell.sh

.DEFAULT_GOAL := help

include $(subst $(space),\ ,$(ROOT_DIR))/internal/projectpaths/layout.env

TOOL_BIN ?= $(ROOT_DIR)/.tools/bin
GOLANGCI_LINT_VERSION := v2.14.0
# Honor native Go configuration unless a legacy Make cache override is supplied.
GO_CACHE ?= $(if $(CACHE_ROOT),$(CACHE_ROOT)/go-build,$(shell go env GOCACHE))
GO_MOD_CACHE ?= $(if $(CACHE_ROOT),$(CACHE_ROOT)/go-mod,$(shell go env GOMODCACHE))
GOLANGCI_LINT_CACHE ?= $(ROOT_DIR)/.cache/golangci-lint
# Each test run keeps its complete go test events and console output in a new directory here.
TEST_LOG_DIR ?= $(ROOT_DIR)/$(AL_PROJECT_CACHE)/test-logs
RELEASE_PREFLIGHT_ARTIFACT_ROOT ?= $(ROOT_DIR)/$(AL_PROJECT_WORKING)/release-preflight

# Prune excluded directory roots before descent; -not -path still traverses them.
GO_FILES_FIND_CMD := find . \( -path './.git' -o -path './.tools' -o -path './.cache' -o -path './.claude' -o -path './.codex' -o -path './.gemini' -o -path './.agy' -o -path './.antigravitycli' -o -path './.agents' -o -path './.agent-layer' -o -path './.muse-config' -o -path './.muse-data' -o -path './tmp' \) -prune -o -type f -name '*.go'

AL_VERSION ?= dev
DIST_DIR ?= dist
RELEASE_BINARIES := al-darwin-arm64 al-darwin-amd64 al-linux-arm64 al-linux-amd64

.PHONY: help
help: ## Show available targets
	@awk 'BEGIN {FS = ":.*##"} /^[a-zA-Z0-9_.-]+:.*##/ {printf "  %-18s %s\n", $$1, $$2}' $(call al_shell_quote,$(ROOT_DIR)/Makefile)

.PHONY: tools
tools: ## Install pinned Go tools into $(TOOL_BIN)
	@./scripts/install-go-tools.sh "$(TOOL_BIN)" "$(GO_CACHE)" "$(GO_MOD_CACHE)" "$(GOLANGCI_LINT_VERSION)" goimports golangci-lint gotestsum deadcode

.PHONY: release-tools
release-tools: ## Install pinned release-only Go tools into $(TOOL_BIN)
	@./scripts/install-go-tools.sh "$(TOOL_BIN)" "$(GO_CACHE)" "$(GO_MOD_CACHE)" "$(GOLANGCI_LINT_VERSION)" govulncheck

.PHONY: check-goimports
check-goimports: ## Fail if goimports is missing
	@if [[ ! -x "$(TOOL_BIN)/goimports" ]]; then \
	  echo "goimports not found at $(TOOL_BIN)/goimports. Run: make tools" >&2; \
	  exit 1; \
	fi

.PHONY: check-golangci-lint
check-golangci-lint: ## Fail if golangci-lint is missing
	@if [[ ! -x "$(TOOL_BIN)/golangci-lint" ]]; then \
	  echo "golangci-lint not found at $(TOOL_BIN)/golangci-lint. Run: make tools" >&2; \
	  exit 1; \
	fi

.PHONY: check-gotestsum
check-gotestsum: ## Fail if gotestsum is missing
	@if [[ ! -x "$(TOOL_BIN)/gotestsum" ]]; then \
	  echo "gotestsum not found at $(TOOL_BIN)/gotestsum. Run: make tools" >&2; \
	  exit 1; \
	fi

.PHONY: check-deadcode
check-deadcode: ## Fail if deadcode is missing
	@if [[ ! -x "$(TOOL_BIN)/deadcode" ]]; then \
	  echo "deadcode not found at $(TOOL_BIN)/deadcode. Run: make tools" >&2; \
	  exit 1; \
	fi

.PHONY: check-govulncheck
check-govulncheck: ## Fail if govulncheck is missing
	@if [[ ! -x "$(TOOL_BIN)/govulncheck" ]]; then \
	  echo "govulncheck not found at $(TOOL_BIN)/govulncheck. Run: make release-tools" >&2; \
	  exit 1; \
	fi

.PHONY: check-tools
check-tools: check-goimports check-golangci-lint check-gotestsum check-deadcode ## Fail if any required tool is missing

.PHONY: fmt
fmt: check-goimports ## Format Go files (gofmt + goimports)
	@$(GO_FILES_FIND_CMD) -print0 | xargs -0 gofmt -w
	@$(GO_FILES_FIND_CMD) -print0 | xargs -0 "$(TOOL_BIN)/goimports" -local "github.com/conn-castle/agent-layer" -w

.PHONY: fmt-check
fmt-check: check-goimports ## Check Go formatting (gofmt + goimports)
	@out="$$($(GO_FILES_FIND_CMD) -print0 | xargs -0 gofmt -l)"; \
	  if [[ -n "$$out" ]]; then echo "gofmt needed for:" >&2; echo "$$out" >&2; exit 1; fi
	@out="$$($(GO_FILES_FIND_CMD) -print0 | xargs -0 "$(TOOL_BIN)/goimports" -local "github.com/conn-castle/agent-layer" -l)"; \
	  if [[ -n "$$out" ]]; then echo "goimports needed for:" >&2; echo "$$out" >&2; exit 1; fi

.PHONY: lint
lint: check-golangci-lint ## Run golangci-lint
	@mkdir -p "$(GOLANGCI_LINT_CACHE)"
	@GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_CACHE)" "$(TOOL_BIN)/golangci-lint" run ./...

.PHONY: shell-syntax-check
shell-syntax-check: ## Parse every tracked or untracked, non-ignored *.sh file without executing it
	@git ls-files -z --cached --others --exclude-standard -- '*.sh' | \
	  while IFS= read -r -d '' file; do \
	    [[ ! -e "$$file" ]] || bash -n -- "$$file" || exit $$?; \
	  done

.PHONY: lint-ci-local
lint-ci-local: check-golangci-lint ## Run fresh-cache Linux-targeted and native-host lint
	@tmp_root="$$(mktemp -d "$${TMPDIR:-/tmp}/agent-layer-lint-ci-local.XXXXXX")"; \
	  trap 'chmod -R u+w "$$tmp_root" 2>/dev/null || true; rm -rf "$$tmp_root"' EXIT; \
	  mkdir -p "$$tmp_root/go-build" "$$tmp_root/go-mod" "$$tmp_root/golangci-lint"; \
	  GOCACHE="$$tmp_root/go-build" GOMODCACHE="$$tmp_root/go-mod" go mod download; \
	  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
	    GOCACHE="$$tmp_root/go-build" \
	    GOMODCACHE="$$tmp_root/go-mod" \
	    GOLANGCI_LINT_CACHE="$$tmp_root/golangci-lint" \
	    "$(TOOL_BIN)/golangci-lint" run ./...; \
	  GOCACHE="$$tmp_root/go-build" \
	    GOMODCACHE="$$tmp_root/go-mod" \
	    GOLANGCI_LINT_CACHE="$$tmp_root/golangci-lint" \
	    "$(TOOL_BIN)/golangci-lint" run ./...

# standard-quiet drops per-test PASS lines but, unlike pkgname, keeps package-level output
# visible alongside go stderr, skips, and failures. The JSON file holds every test event; tee
# keeps the console transcript because go command stderr never reaches the JSON file.
# go test exits 0 when a test binary is replaced or exits through a raw syscall, so
# checktestevents fails the run when a started package has no package-level result.
.PHONY: test
test: check-gotestsum ## Run tests
	@mkdir -p "$(GO_CACHE)" "$(GO_MOD_CACHE)" "$(TEST_LOG_DIR)"
	@log_dir="$$(mktemp -d "$(TEST_LOG_DIR)/test-$$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")"; status=0; \
	  GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" "$(TOOL_BIN)/gotestsum" --format standard-quiet --jsonfile "$$log_dir/go-test.jsonl" -- ./... 2>&1 | tee "$$log_dir/output.log" || status=$$?; \
	  if [[ $$status -eq 0 ]]; then \
	    GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go run -tags tools ./internal/tools/checktestevents "$$log_dir/go-test.jsonl" 2>&1 | tee -a "$$log_dir/output.log" || status=$$?; \
	  fi; \
	  echo "Full test logs: $$log_dir (go-test.jsonl: all go test events; output.log: this output)"; \
	  exit $$status

.PHONY: test-deepswe-planner test-swe-rebench-planner
test-deepswe-planner: ## Verify the website task-correlation evidence
	@node --test scripts/test-deepswe-planner.js

test-swe-rebench-planner: ## Verify the SWE-rebench V2 snapshot builder and CLI selector
	@node --test scripts/test-swe-rebench-planner.js

.PHONY: refresh-deepswe-planner-data
refresh-deepswe-planner-data: ## Download the official DeepSWE snapshot and regenerate planner data
	@mkdir -p $(AL_PROJECT_CACHE)/deepswe-planner-data
	@curl --fail --location --retry 3 --output $(AL_PROJECT_CACHE)/deepswe-planner-data/trials.json https://deepswe.datacurve.ai/artifacts/v1.1/trials.json
	@curl --fail --location --retry 3 --output $(AL_PROJECT_CACHE)/deepswe-planner-data/tasks.json https://deepswe.datacurve.ai/artifacts/v1.1/tasks.json
	@node scripts/build-deepswe-planner-data.js \
	  --trials $(AL_PROJECT_CACHE)/deepswe-planner-data/trials.json \
	  --tasks $(AL_PROJECT_CACHE)/deepswe-planner-data/tasks.json \
	  --output site/static/deepswe-planner/app/data.js \
	  --retrieved-at "$$(date -u +%Y-%m-%dT%H:%M:%S.000Z)"

CI_RACE_PACKAGES := ./internal/agentdispatch/... ./internal/musepolicy/... ./internal/sync/... ./internal/install/... ./internal/warnings/... ./internal/projectlock/... ./internal/skillimport/... ./internal/ownedprocess/... ./internal/gitrepo/... ./internal/agentoptions/... ./internal/probe/...

.PHONY: test-race
test-race: ## Run race detector for concurrency-critical packages
	@mkdir -p "$(GO_CACHE)" "$(GO_MOD_CACHE)"
	@GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go test -race $(CI_RACE_PACKAGES)

.PHONY: dead-code
dead-code: check-deadcode ## Run dead code analysis across all packages (test-aware); fails on findings
	@mkdir -p "$(GO_CACHE)" "$(GO_MOD_CACHE)"
	@rc=0; out="$$(GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" "$(TOOL_BIN)/deadcode" -test ./... 2>&1)" || rc=$$?; \
	  if [[ $$rc -ne 0 ]]; then echo "$$out" >&2; echo "deadcode failed (exit $$rc); see output above" >&2; exit $$rc; fi; \
	  if [[ -n "$$out" ]]; then echo "$$out" >&2; echo "dead code detected (deadcode always exits 0; non-empty output fails this target)" >&2; exit 1; fi

.PHONY: dead-code-entrypoints
dead-code-entrypoints: check-deadcode ## Run dead code analysis from CLI entrypoints only; fails on findings
	@mkdir -p "$(GO_CACHE)" "$(GO_MOD_CACHE)"
	@rc=0; out="$$(GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" "$(TOOL_BIN)/deadcode" -test ./cmd/al ./cmd/al-benchmark ./cmd/publish-site 2>&1)" || rc=$$?; \
	  if [[ $$rc -ne 0 ]]; then echo "$$out" >&2; echo "deadcode failed (exit $$rc); see output above" >&2; exit $$rc; fi; \
	  if [[ -n "$$out" ]]; then echo "$$out" >&2; echo "dead code detected (deadcode always exits 0; non-empty output fails this target)" >&2; exit 1; fi

.PHONY: tidy
tidy: ## Run go mod tidy
	@mkdir -p "$(GO_CACHE)" "$(GO_MOD_CACHE)"
	@GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go mod tidy

.PHONY: tidy-check
tidy-check: ## Verify go.mod/go.sum are tidy
	@mkdir -p "$(GO_CACHE)" "$(GO_MOD_CACHE)"
	@tmp_mod="$$(mktemp)" && tmp_sum="$$(mktemp)" && \
	  cp go.mod "$$tmp_mod" && cp go.sum "$$tmp_sum" && \
	  trap 'cp "$$tmp_mod" go.mod 2>/dev/null || true; cp "$$tmp_sum" go.sum 2>/dev/null || true; rm -f "$$tmp_mod" "$$tmp_sum"' EXIT && \
	  GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go mod tidy && \
	  if ! cmp -s "$$tmp_mod" go.mod || ! cmp -s "$$tmp_sum" go.sum; then \
	    echo "go mod tidy changed go.mod or go.sum" >&2; \
	    diff -u "$$tmp_mod" go.mod >&2 || true; \
	    diff -u "$$tmp_sum" go.sum >&2 || true; \
	    exit 1; \
	  fi

.PHONY: coverage
coverage: check-gotestsum ## Run tests with coverage reporting and write coverage.out
	@mkdir -p "$(GO_CACHE)" "$(GO_MOD_CACHE)" "$(TEST_LOG_DIR)"
	@log_dir="$$(mktemp -d "$(TEST_LOG_DIR)/coverage-$$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")"; status=0; \
	  GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" "$(TOOL_BIN)/gotestsum" --format standard-quiet --jsonfile "$$log_dir/go-test.jsonl" -- ./... -coverprofile=coverage.out 2>&1 | tee "$$log_dir/output.log" || status=$$?; \
	  if [[ $$status -eq 0 ]]; then \
	    GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go run -tags tools ./internal/tools/checktestevents "$$log_dir/go-test.jsonl" 2>&1 | tee -a "$$log_dir/output.log" || status=$$?; \
	  fi; \
	  if [[ $$status -eq 0 ]]; then \
	    GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go run -tags tools ./internal/tools/coverreport -profile coverage.out 2>&1 | tee -a "$$log_dir/output.log" || status=$$?; \
	  fi; \
	  echo "Full test logs: $$log_dir (go-test.jsonl: all go test events; output.log: this output)"; \
	  exit $$status

.PHONY: test-release
test-release: ## Run release artifact tests
	@./scripts/test-release.sh

.PHONY: test-e2e
test-e2e: ## Run end-to-end tests (offline — uses cached binaries only)
	@./scripts/test-e2e.sh

.PHONY: test-e2e-online
test-e2e-online: ## Run e2e tests with online upgrade binary downloads
	@AL_E2E_ONLINE=1 ./scripts/test-e2e.sh

.PHONY: test-muse-fixture
test-muse-fixture: ## Verify native fixture isolation and cleanup without launching Muse
	@python3 scripts/test-muse-fixture.py

MUSE_NATIVE_CACHE := $(AL_PROJECT_CACHE)/muse-native
MUSE_NATIVE_OUTPUT := $(AL_PROJECT_WORKING)/muse-native

.PHONY: native-muse-paths
native-muse-paths:
	@printf 'cache=%s\noutput=%s\n' "$(MUSE_NATIVE_CACHE)/bin" "$(MUSE_NATIVE_OUTPUT)"

.PHONY: test-muse-native
test-muse-native: test-muse-fixture ## Test pinned native Muse with local fixtures (Linux/macOS, no credentials)
	@mkdir -p "$(MUSE_NATIVE_CACHE)"
	@go build -o "$(MUSE_NATIVE_CACHE)/al" ./cmd/al
	@python3 scripts/test-muse-native.py --al "$(MUSE_NATIVE_CACHE)/al" --output "$(MUSE_NATIVE_OUTPUT)"
	@python3 scripts/test-muse-native-review.py --al "$(MUSE_NATIVE_CACHE)/al" --output "$(MUSE_NATIVE_OUTPUT)"

.PHONY: test-codex-mcp-native
test-codex-mcp-native: al-dev-build ## Verify installed Codex MCP startup and context without inference
	@python3 scripts/test-codex-mcp-native.py --al $(AL_DEV_BIN_DIR)/al

.PHONY: test-codex-dispatch-wait-live
test-codex-dispatch-wait-live: al-dev-build ## Run paid local Codex dispatch-wait polling test (never CI)
	@AL_LIVE_CODEX_DISPATCH_WAIT=1 go test -tags=live_codex -count=1 -run '^TestCodexDispatchWaitStaysDirect$$' -v ./internal/sync

.PHONY: docs-upgrade-check
docs-upgrade-check: ## Validate upgrade contract docs for a release tag (set RELEASE_TAG=vX.Y.Z)
	@if [[ -z "$${RELEASE_TAG:-}" ]]; then \
	  echo "RELEASE_TAG is required (example: make docs-upgrade-check RELEASE_TAG=v0.7.0)" >&2; \
	  exit 1; \
	fi
	@./scripts/check-upgrade-docs.sh --tag "$${RELEASE_TAG}"

.PHONY: docs-cta-check
docs-cta-check: ## Validate upgrade CTA syntax in core docs/messages
	@./scripts/check-upgrade-ctas.sh

.PHONY: website-build-check
website-build-check: ## Publish site into a website checkout and run Docusaurus build (set SITE_BUILD_TAG=vX.Y.Z WEBSITE_REPO_DIR=path)
	@if [[ -z "$${SITE_BUILD_TAG:-}" ]]; then \
	  echo "SITE_BUILD_TAG is required (example: make website-build-check SITE_BUILD_TAG=v999.0.0 WEBSITE_REPO_DIR=agent-layer-web)" >&2; \
	  exit 1; \
	fi
	@if [[ -z "$${WEBSITE_REPO_DIR:-}" ]]; then \
	  echo "WEBSITE_REPO_DIR is required (example: make website-build-check SITE_BUILD_TAG=v999.0.0 WEBSITE_REPO_DIR=agent-layer-web)" >&2; \
	  exit 1; \
	fi
	@if [[ "$${SKIP_NPM_CI:-0}" != "1" || ! -d "$${WEBSITE_REPO_DIR}/node_modules" ]]; then \
	  npm --prefix "$${WEBSITE_REPO_DIR}" ci; \
	fi
	@GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go run ./cmd/publish-site \
	  --tag "$${SITE_BUILD_TAG}" \
	  --repo-b-dir "$${WEBSITE_REPO_DIR}"
	@npm --prefix "$${WEBSITE_REPO_DIR}" run build
	@python3 scripts/test-check-website-assets.py
	@python3 scripts/check-website-assets.py "$${WEBSITE_REPO_DIR}/build"

.PHONY: ci-test
ci-test: check-gotestsum ## Run all tests once with full coverage and race detection on concurrency-critical packages
	@mkdir -p "$(GO_CACHE)" "$(GO_MOD_CACHE)" "$(TEST_LOG_DIR)"
	@set -o pipefail; \
	  log_dir="$$(mktemp -d "$(TEST_LOG_DIR)/ci-test-$$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")"; status=0; \
	  GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go list $(CI_RACE_PACKAGES) | sort -u > "$$log_dir/race.pkgs"; \
	  GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go list ./... | sort -u > "$$log_dir/all.pkgs"; \
	  comm -23 "$$log_dir/all.pkgs" "$$log_dir/race.pkgs" > "$$log_dir/rest.pkgs"; \
	  race_pkgs=(); while IFS= read -r pkg; do [[ -n "$$pkg" ]] && race_pkgs+=("$$pkg"); done < "$$log_dir/race.pkgs"; \
	  rest_pkgs=(); while IFS= read -r pkg; do [[ -n "$$pkg" ]] && rest_pkgs+=("$$pkg"); done < "$$log_dir/rest.pkgs"; \
	  rest_pid=""; \
	  trap 'if [[ -n "$$rest_pid" ]]; then kill "$$rest_pid" 2>/dev/null || true; fi' INT TERM; \
	  if [[ $${#rest_pkgs[@]} -gt 0 ]]; then \
	    : > "$$log_dir/output-rest.log"; \
	    GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" "$(TOOL_BIN)/gotestsum" --format standard-quiet --jsonfile "$$log_dir/go-test-rest.jsonl" -- -p 1 -covermode=atomic -coverprofile="$$log_dir/rest.cover" "$${rest_pkgs[@]}" > "$$log_dir/output-rest.log" 2>&1 & \
	    rest_pid=$$!; \
	  fi; \
	  if [[ $${#race_pkgs[@]} -gt 0 ]]; then \
	    GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" "$(TOOL_BIN)/gotestsum" --format standard-quiet --jsonfile "$$log_dir/go-test-race.jsonl" -- -race -covermode=atomic -coverprofile="$$log_dir/race.cover" "$${race_pkgs[@]}" 2>&1 | tee "$$log_dir/output-race.log" || status=$$?; \
	  fi; \
	  if [[ -n "$$rest_pid" ]]; then \
	    if kill -0 "$$rest_pid" 2>/dev/null; then \
	      tail -n +1 -f "$$log_dir/output-rest.log" & \
	      tail_pid=$$!; \
	      wait "$$rest_pid" || status=$$?; \
	      kill "$$tail_pid" 2>/dev/null || true; \
	      wait "$$tail_pid" 2>/dev/null || true; \
	    else \
	      wait "$$rest_pid" || status=$$?; \
	      cat "$$log_dir/output-rest.log"; \
	    fi; \
	    rest_pid=""; \
	  fi; \
	  cat "$$log_dir"/output-*.log > "$$log_dir/output.log" 2>/dev/null || true; \
	  if [[ $$status -eq 0 && -f "$$log_dir/go-test-race.jsonl" ]]; then \
	    GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go run -tags tools ./internal/tools/checktestevents "$$log_dir/go-test-race.jsonl" 2>&1 | tee -a "$$log_dir/output.log" || status=$$?; \
	  fi; \
	  if [[ $$status -eq 0 && -f "$$log_dir/go-test-rest.jsonl" ]]; then \
	    GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go run -tags tools ./internal/tools/checktestevents "$$log_dir/go-test-rest.jsonl" 2>&1 | tee -a "$$log_dir/output.log" || status=$$?; \
	  fi; \
	  if [[ $$status -eq 0 ]]; then \
	    printf 'mode: atomic\n' > coverage.out; \
	    if [[ -f "$$log_dir/race.cover" ]]; then tail -n +2 "$$log_dir/race.cover" >> coverage.out; fi; \
	    if [[ -f "$$log_dir/rest.cover" ]]; then tail -n +2 "$$log_dir/rest.cover" >> coverage.out; fi; \
	    GOCACHE="$(GO_CACHE)" GOMODCACHE="$(GO_MOD_CACHE)" go run -tags tools ./internal/tools/coverreport -profile coverage.out 2>&1 | tee -a "$$log_dir/output.log" || status=$$?; \
	  fi; \
	  echo "Full test logs: $$log_dir (go-test-race.jsonl, go-test-rest.jsonl, output.log)"; \
	  exit $$status

.PHONY: release-preflight
release-preflight: ## Validate upgrade docs, build unsigned release artifacts, and scan them fast (set RELEASE_TAG=vX.Y.Z)
	@if [[ -z "$${RELEASE_TAG:-}" ]]; then \
	  echo "RELEASE_TAG is required (example: make release-preflight RELEASE_TAG=v0.8.0)" >&2; \
	  exit 1; \
	fi
	@./scripts/check-upgrade-docs.sh --tag "$${RELEASE_TAG}"
	@$(MAKE) check-govulncheck
	@if [[ " $${MAKEFLAGS} " == *" -n "* || ( "$(firstword $(MAKEFLAGS))" != -* && "$(firstword $(MAKEFLAGS))" == *n* ) ]]; then exit 0; fi; \
	  artifact_root="$(RELEASE_PREFLIGHT_ARTIFACT_ROOT)"; \
	  mkdir -p "$$artifact_root"; \
	  artifact_dir="$$(mktemp -d "$$artifact_root/$${RELEASE_TAG}.XXXXXX")"; \
	  trap 'status=$$?; if [[ $$status -ne 0 ]]; then echo "Release preflight artifacts retained: $$artifact_dir" >&2; fi; exit $$status' EXIT; \
	  echo "Release preflight artifacts: $$artifact_dir"; \
	  echo "Building unsigned release artifacts for $${RELEASE_TAG}"; \
	  AL_CODESIGN_IDENTITY= AL_REQUIRE_CODESIGN=0 AL_VERSION="$${RELEASE_TAG}" DIST_DIR="$$artifact_dir" ./scripts/build-release.sh; \
	  $(MAKE) release-vuln-check DIST_DIR="$$artifact_dir"

.PHONY: release release-rehearsal release-probe release-certify release-catalog-certify
release: ## Dispatch single-run release workflow on clean, pushed main (set AL_VERSION=vX.Y.Z)
	@AL_VERSION="$(AL_VERSION)" AL_RELEASE_REHEARSAL=0 ./scripts/release.sh

release-rehearsal: ## Dispatch nonpublishing signed release dry-run on clean, pushed main (set AL_VERSION=vX.Y.Z)
	@AL_VERSION="$(AL_VERSION)" AL_RELEASE_REHEARSAL=1 ./scripts/release.sh

release-probe: ## Probe all locally enabled Agent Dispatch providers in parallel for release evidence
	@./scripts/probe-release-dispatch.sh

release-certify: ## Verify CI readiness and run optional signed release rehearsal (set AL_VERSION=vX.Y.Z)
	@AL_VERSION="$(AL_VERSION)" ./scripts/certify-release.sh

release-catalog-certify: release-certify ## Compatibility alias for release-certify; no catalog downloads

.PHONY: benchmark-install benchmark-contract-check benchmark-boundary-check
benchmark-install: ## Install the optional companion from this checkout into GOBIN (or Go's default bin directory)
	@go install ./cmd/al-benchmark

benchmark-contract-check: ## Test pinned Pier contracts with Python fixtures; no Docker images or inference
	@go test -tags benchmark_contract ./internal/benchmark -count=1

benchmark-boundary-check: ## Reject benchmark engine dependencies in the core CLI
	@bash scripts/check-benchmark-boundary.sh

.PHONY: release-dist
release-dist: test-release ## Build release artifacts (cross-compile)
	@AL_VERSION="$(AL_VERSION)" DIST_DIR="$(DIST_DIR)" ./scripts/build-release.sh

.PHONY: release-vuln-check
release-vuln-check: check-govulncheck ## Scan every release executable for known vulnerable symbols in parallel (set DIST_DIR=dist)
	@for binary in $(RELEASE_BINARIES); do \
	  path="$(DIST_DIR)/$$binary"; \
	  if [[ ! -f "$$path" ]]; then echo "Release binary not found: $$path" >&2; exit 1; fi; \
	done
	@pids=(); \
	  tmp_dir="$$(mktemp -d)"; \
	  trap 'rm -rf "$$tmp_dir"' EXIT; \
	  for binary in $(RELEASE_BINARIES); do \
	    ( \
	      echo "Scanning release binary: $(DIST_DIR)/$$binary"; \
	      "$(TOOL_BIN)/govulncheck" -mode=binary "$(DIST_DIR)/$$binary" \
	    ) > "$$tmp_dir/$$binary.log" 2>&1 & \
	    pids+=("$$!"); \
	  done; \
	  failed=0; \
	  for pid in "$${pids[@]}"; do \
	    wait "$$pid" || failed=1; \
	  done; \
	  for binary in $(RELEASE_BINARIES); do \
	    cat "$$tmp_dir/$$binary.log"; \
	  done; \
	  exit "$$failed"

.PHONY: setup
setup: ## Run one-time setup for this clone
	@./scripts/setup.sh

.PHONY: test-e2e-harness
test-e2e-harness: ## Run e2e harness self-tests (auth, helpers, dispatch)
	@status=0; \
	  ./scripts/test-e2e/test-harness-auth.sh || status=1; \
	  ./scripts/test-e2e/test-agent-dispatch-harness.sh || status=1; \
	  exit $$status

.PHONY: test-e2e-ci
test-e2e-ci: ## Run e2e tests for CI (online downloads, upgrade scenarios required)
	@AL_E2E_ONLINE=1 AL_E2E_REQUIRE_UPGRADE=1 ./scripts/test-e2e.sh

.PHONY: check-project-paths
check-project-paths: ## Check path-generated files and the hand-maintained ignore template
	@go run -tags tools ./internal/tools/projectlayout -check

.PHONY: ci
ci: check-project-paths tidy-check fmt-check lint shell-syntax-check benchmark-boundary-check dead-code ci-test test-muse-fixture test-deepswe-planner test-swe-rebench-planner test-release test-e2e-harness test-e2e-ci docs-cta-check ## Run CI checks locally

.PHONY: dev
dev: ## Fast local formatting and lint loop
	@$(MAKE) fmt
	@$(MAKE) lint

# Local dev targets — run al subcommands against this repo's own .agent-layer using source
# Source commands must bypass release pins even outside an agent dev session.
# Shell words for explicit paths must also preserve literal $, backticks and quotes.
al_shell_quote = '$(subst ','"'"',$(1))'
# Source sync, upgrade and wizard keep the caller's environment, including the
# dispatch context sync reads, but never the installed al entry a parent release
# MCP server exported: sync would record it. AL_RUN starts each recipe line.
AL_RUN = unset AL_INSTALLED_EXECUTABLE; $(AL_DEV_LAUNCH_ENV) $(call al_shell_quote,$(AL_DEV_BIN))
AL_DEV_BIN_DIR := $(ROOT_DIR)/$(AL_PROJECT_CACHE)/dev-bin
AL_DEV_BIN := $(AL_DEV_BIN_DIR)/al
AL_DEV_LAUNCH_ENV := PATH=$(call al_shell_quote,$(AL_DEV_BIN_DIR)):"$$PATH" AL_DEV_BYPASS_VERSION_DISPATCH=1 AL_DEV_EXECUTABLE=$(call al_shell_quote,$(AL_DEV_BIN)) AL_DEV_SOURCE_ROOT=$(call al_shell_quote,$(ROOT_DIR))
AL_MANAGED_AGENT_ENV := AL_RUN_DIR AL_RUN_ID AL_DISPATCH_CALLER_AGENT AL_DISPATCH_ACTIVE AL_DISPATCH_MAX_DEPTH AL_SHIM_ACTIVE AL_DEV_BYPASS_VERSION_DISPATCH AL_DEV_EXECUTABLE AL_DEV_SOURCE_ROOT AL_INSTALLED_EXECUTABLE CODEX_HOME CLAUDE_CONFIG_DIR AGY_CLI_DISABLE_AUTO_UPDATE GROK_HOME

.PHONY: al-dev-path
al-dev-path: ## Print the path of the development al executable
	@printf '%s\n' $(call al_shell_quote,$(AL_DEV_BIN))

.PHONY: al-dev-build
al-dev-build: ## Build source al for development commands that launch child processes
	@mkdir -p $(call al_shell_quote,$(AL_DEV_BIN_DIR))
	@dev_tmp=$$(mktemp $(call al_shell_quote,$(AL_DEV_BIN).build-XXXXXX)) || exit $$?; \
	trap 'rm -f "$$dev_tmp"' EXIT; \
	GOCACHE=$(call al_shell_quote,$(GO_CACHE)) GOMODCACHE=$(call al_shell_quote,$(GO_MOD_CACHE)) go build -o "$$dev_tmp" ./cmd/al || exit $$?; \
	if [ -x $(call al_shell_quote,$(AL_DEV_BIN)) ] && cmp -s "$$dev_tmp" $(call al_shell_quote,$(AL_DEV_BIN)); then \
	  echo "Development executable unchanged; MCP servers already running it need no reconnect."; \
	else \
	  mv -f "$$dev_tmp" $(call al_shell_quote,$(AL_DEV_BIN)) || exit $$?; \
	  echo "Development executable replaced; snapshotted MCP servers keep serving their original code; servers running in place still refuse new dispatch work until reconnected. Reconnect to run this build."; \
	fi

# Tracked repo sources that upgrade would otherwise offer to delete as unknown.
# This repo tracks issues on GitHub, so al-upgrade drops the unmodified ledger
# template that upgrade restores.
AL_REPO_KEEP_PATHS := .agent-layer/repo-profile.toml .agent-layer/skills/dogfood docs/agent-layer/ROADMAP.md

.PHONY: al-upgrade
al-upgrade: al-dev-build ## Upgrade this repo's .agent-layer using current source
	@cd $(call al_shell_quote,$(ROOT_DIR)) && keep=.agent-layer/upgrade-keep-list; \
	if [ -s "$$keep" ] && [ -n "$$(tail -c 1 "$$keep")" ]; then echo >> "$$keep"; fi; \
	for path in $(AL_REPO_KEEP_PATHS); do \
	  grep -qxF "$$path" "$$keep" 2>/dev/null || printf '%s\n' "$$path" >> "$$keep"; \
	done
	@$(AL_RUN) upgrade
	@cd $(call al_shell_quote,$(ROOT_DIR)) && if cmp -s docs/agent-layer/ISSUES.md .agent-layer/templates/docs/ISSUES.md; then \
	  rm -f docs/agent-layer/ISSUES.md; \
	fi

.PHONY: al-sync
al-sync: al-dev-build ## Sync this repo's generated agent files using current source
	@$(AL_RUN) sync

.PHONY: al-wizard
al-wizard: al-dev-build ## Run al wizard against this repo using current source
	@$(AL_RUN) wizard

.PHONY: al-doctor
al-doctor: al-dev-build ## Run al doctor against this repo using current source
	@unset $(AL_MANAGED_AGENT_ENV); $(AL_DEV_LAUNCH_ENV) $(call al_shell_quote,$(AL_DEV_BIN)) doctor

.PHONY: al-claude
al-claude: al-dev-build ## Run al claude against this repo using current source
	@unset $(AL_MANAGED_AGENT_ENV); $(AL_DEV_LAUNCH_ENV) $(call al_shell_quote,$(AL_DEV_BIN)) claude

.PHONY: al-codex
al-codex: al-dev-build ## Run al codex against this repo using current source
	@unset $(AL_MANAGED_AGENT_ENV); $(AL_DEV_LAUNCH_ENV) $(call al_shell_quote,$(AL_DEV_BIN)) codex

.PHONY: al-agy
al-agy: al-dev-build ## Run al agy against this repo using current source
	@unset $(AL_MANAGED_AGENT_ENV); $(AL_DEV_LAUNCH_ENV) $(call al_shell_quote,$(AL_DEV_BIN)) agy

.PHONY: al-copilot
al-copilot: al-dev-build ## Run al copilot against this repo using current source
	@unset $(AL_MANAGED_AGENT_ENV); $(AL_DEV_LAUNCH_ENV) $(call al_shell_quote,$(AL_DEV_BIN)) copilot

.PHONY: al-grok
al-grok: al-dev-build ## Run al grok against this repo using current source
	@unset $(AL_MANAGED_AGENT_ENV); $(AL_DEV_LAUNCH_ENV) $(call al_shell_quote,$(AL_DEV_BIN)) grok

.PHONY: al-muse
al-muse: al-dev-build ## Run al muse against this repo using current source
	@unset $(AL_MANAGED_AGENT_ENV); $(AL_DEV_LAUNCH_ENV) $(call al_shell_quote,$(AL_DEV_BIN)) muse
