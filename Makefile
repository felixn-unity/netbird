.PHONY: ui-embed-stub lint lint-all lint-install setup-hooks test-unit test-privileged build-backend
GOLANGCI_LINT := $(shell pwd)/bin/golangci-lint

# Install golangci-lint locally if needed
$(GOLANGCI_LINT):
	@echo "Installing golangci-lint..."
	@mkdir -p ./bin
	@GOBIN=$(shell pwd)/bin go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest

# Lint only changed files (fast, for pre-push)
lint: $(GOLANGCI_LINT) ui-embed-stub
	@echo "Running lint on changed files..."
	@$(GOLANGCI_LINT) run --new-from-rev=origin/main --timeout=2m

# Lint entire codebase (slow, matches CI)
lint-all: $(GOLANGCI_LINT) ui-embed-stub
	@echo "Running lint on all files..."
	@$(GOLANGCI_LINT) run --timeout=12m

# client/ui embeds frontend/dist, which only exists after a pnpm build and is
# gitignored. Lint needs a placeholder for the embed pattern, as CI does.
ui-embed-stub:
	@[ -d client/ui/frontend/dist ] || { mkdir -p client/ui/frontend/dist && touch client/ui/frontend/dist/.embed-placeholder; }

# Just install the linter
lint-install: $(GOLANGCI_LINT)

# Build every backend service into ./bin. Management and the combined server
# need cgo for the sqlite store, matching .goreleaser.yaml.
build-backend:
	@mkdir -p ./bin
	@echo "Building backend services into ./bin..."
	@CGO_ENABLED=1 go build -o ./bin/netbird-mgmt ./management
	@CGO_ENABLED=1 go build -o ./bin/netbird-server ./combined
	@CGO_ENABLED=0 go build -o ./bin/netbird-signal ./signal
	@CGO_ENABLED=0 go build -o ./bin/netbird-relay ./relay
	@CGO_ENABLED=0 go build -o ./bin/netbird-proxy ./proxy/cmd/proxy
	@CGO_ENABLED=0 go build -o ./bin/netbird-upload ./upload-server

# Setup git hooks for all developers
setup-hooks:
	@git config core.hooksPath .githooks
	@chmod +x .githooks/pre-push .githooks/commit-msg
	@echo "✅ Git hooks configured! Pre-push runs 'make lint' and 'make build-backend'; commit-msg refuses attribution trailers"

# Host-safe unit tests: excludes the privileged-tagged tests (root / system-mutating).
# Runs as a normal user with no sudo and leaves host networking untouched.
test-unit:
	@go test -tags devcert -timeout 10m ./...

# Privileged suite: runs the `privileged`-tagged tests inside a --privileged
# --cap-add=NET_ADMIN container via the ory/dockertest harness. Requires Docker.
# Narrow the run with env vars, e.g.:
#   PRIV_RUN=TestNftablesManager PRIV_PKGS=./client/firewall/nftables/... make test-privileged
test-privileged:
	@go test -tags 'devcert privileged' -timeout 30m -run TestRunPrivilegedSuiteInDocker -v ./client/testutil/privileged/...
