.DEFAULT_GOAL := help

.PHONY: vm juno

ifeq ($(VM_DEBUG),true)
    GO_TAGS = -tags vm_debug
    COMPACTFELT_GO_TAGS = -tags vm_debug,compactfelt
    VM_TARGET = debug
else
    GO_TAGS =
    COMPACTFELT_GO_TAGS = -tags compactfelt
    VM_TARGET = all
endif

ifeq ($(shell uname -s),Darwin)
	export CGO_LDFLAGS=-framework Foundation -framework SystemConfiguration

	# Set macOS deployment target in order to avoid linker warnings linke
	# "ld: warning: object file XX was built for newer macOS version (14.4) than being linked (14.0)"
	export MACOSX_DEPLOYMENT_TARGET=$(shell sw_vers --productVersion)

	# for test-race we need to pass -ldflags to fix linker warnings on macOS
	# see https://github.com/golang/go/issues/61229#issuecomment-1988965927
	TEST_RACE_LDFLAGS=-ldflags=-extldflags=-Wl,-ld_classic

	# Number of processes
	NPROCS = $(shell sysctl hw.ncpu  | grep -o '[0-9]\+')
else
	export CGO_LDFLAGS=-ldl -lm
	TEST_RACE_LDFLAGS=
	NPROCS = $(shell grep -c 'processor' /proc/cpuinfo)
endif

PKG ?= ./...

MAKEFLAGS += -j$(NPROCS)

rustdeps: check-rust vm

juno: rustdeps ## Compile Juno
	@mkdir -p build
	@go build $(GO_TAGS) -a -ldflags="-X main.Version=$(shell git describe --tags)" -o build/juno ./cmd/juno/

juno-cached: ## Cached Juno compilation
	@mkdir -p build
	@go build $(GO_TAGS) -ldflags="-X main.Version=$(shell git describe --tags)" -o build/juno ./cmd/juno/

GO_TOOLCHAIN = $(shell sed -n 's/^toolchain //p' go.mod)
check-go-build: ## Check that build/juno was built with the Go toolchain in go.mod
	@go version build/juno | grep -qx 'build/juno: $(GO_TOOLCHAIN)' || (echo "go.mod toolchain is $(GO_TOOLCHAIN), but $$(go version build/juno)" && exit 1)
	@echo "build/juno was built with $(GO_TOOLCHAIN)"

corpus-gen: ## Build the corpus generator
	@mkdir -p build
	@go build -o build/corpus-gen ./bench/rpc/cmd/corpus-gen

feeder-sim: ## Build the feeder gateway simulator
	@mkdir -p build
	@go build -o build/feeder-sim ./bench/sync/cmd/feeder-sim

MINIMUM_RUST_VERSION = 1.94.1
CURR_RUST_VERSION = $(shell rustc --version | grep -o '[0-9.]\+' | head -n1)
check-rust: ## Ensure rust version is greater than minimum
	@echo "Checking if current rust version >= $(MINIMUM_RUST_VERSION)"
	@printf '%s\n' $(MINIMUM_RUST_VERSION) $(CURR_RUST_VERSION) | sort -V -C || (echo "Rust version must be >= $(MINIMUM_RUST_VERSION).  Found version $(CURR_RUST_VERSION)" && exit 1)
	@echo "Current rust version is $(CURR_RUST_VERSION)"

vm:
	$(MAKE) -C vm/rust $(VM_TARGET)

generate-buf: ## Generate protobuf files
	@buf generate

generate: ## Generate mocks and code
	mkdir -p mocks
	generate-buf
	go generate ./...

clean-testcache: ## Clean Go test cache
	go clean -testcache

# FULL_TESTS=true drops -short, enabling slow tests like the consensus cluster test (which needs more than the default 10m timeout)
ifeq ($(FULL_TESTS),true)
    TEST_MODE_FLAGS = -timeout 30m
else
    TEST_MODE_FLAGS = -short
endif

test: clean-testcache rustdeps ## Run tests
	go test $(GO_TAGS) $(TEST_MODE_FLAGS) ./...

test-new-state: clean-testcache rustdeps ## Run tests with new state
	JUNO_NEW_STATE=true go test $(GO_TAGS) $(TEST_MODE_FLAGS) ./...

test-broadcast: clean-testcache rustdeps ## Run tests with the ring-buffer broadcaster
	JUNO_BROADCAST=true go test $(GO_TAGS) $(TEST_MODE_FLAGS) ./...

test-cached: rustdeps ## Run cached tests
	go test $(GO_TAGS) $(TEST_MODE_FLAGS) ./...

test-compactfelt: rustdeps ## Run tests with the compact felt codec built in
	go test $(COMPACTFELT_GO_TAGS) $(TEST_MODE_FLAGS) ./...

test-race: clean-testcache rustdeps ## Run tests with race detection
	go test $(GO_TAGS) $(TEST_MODE_FLAGS) ./... -race $(TEST_RACE_LDFLAGS)

benchmarks: rustdeps ## Run benchmarks
	go test $(GO_TAGS) ./... -run=^# -bench=. -benchmem

test-cover: clean-testcache rustdeps ## Run tests with coverage in both old- and new-state modes
	mkdir -p coverage
	go test $(GO_TAGS) $(TEST_MODE_FLAGS) -coverpkg=$(PKG) -coverprofile=coverage/coverage.old.out -covermode=atomic $(PKG)
	JUNO_NEW_STATE=true go test $(GO_TAGS) $(TEST_MODE_FLAGS) -coverpkg=$(PKG) -coverprofile=coverage/coverage.new.out -covermode=atomic $(PKG)
	go tool cover -html=coverage/coverage.old.out -o coverage/coverage.html

install-deps: install-gofumpt install-mockgen install-golangci-lint check-rust ## Install dependencies

install-gofumpt:
	go install mvdan.cc/gofumpt@latest

install-mockgen:
	go install go.uber.org/mock/mockgen@latest

install-golangci-lint:
	@which golangci-lint || go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest

install-k6: ## Install the k6 load generator used by the RPC benchmark harness
	go install go.k6.io/k6@latest

lint: install-golangci-lint lint-diff ## Lint the regular build, then core/felt with the compact felt codec
	golangci-lint run
	golangci-lint run --build-tags compactfelt ./core/felt/...

lint-diff: ## Lint changes vs origin/main in both the regular and the compact felt build
	golangci-lint run --config=./.golangci_diff.yaml --new-from-rev=origin/main
	golangci-lint run --config=./.golangci_diff.yaml --new-from-rev=origin/main --build-tags compactfelt

tidy: ## Add missing and remove unused modules
	go mod tidy

# Keep in sync with APKO_VERSION in the Dockerfile.
APKO_VERSION := v1.4.11

apko-lock: ## Pin the latest Wolfi packages for the Docker runtime image
	go run chainguard.dev/apko@$(APKO_VERSION) lock -C docker apko.yaml --output apko.lock.json

rust-format-check: ## Check Rust formatting across all crates
	$(MAKE) -C vm/rust format-check

rust-lint: ## Run clippy on all Rust crates
	$(MAKE) -C vm/rust lint

format: ## Format Go and Rust code
	$(MAKE) -C vm/rust format
	gofumpt -l -w .

clean: ## Clean project builds
	$(MAKE) -C vm/rust clean
	@rm -rf ./build

help: ## Show help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-30s\033[0m %s\n", $$1, $$2}'

feedernode: juno-cached ## Run a feedernode. P2P usage only
	./build/juno \
	--network=sepolia \
	--log-level=debug \
	--db-path=./p2p-dbs/feedernode \
	--p2p \
	--p2p-feeder-node \
	--p2p-addr=/ip4/0.0.0.0/tcp/7777 \
	--p2p-private-key="5f6cdc3aebcc74af494df054876100368ef6126e3a33fa65b90c765b381ffc37a0a63bbeeefab0740f24a6a38dabb513b9233254ad0020c721c23e69bc820089" \

node1: juno-cached ## Run a node №1. P2P usage only
	./build/juno \
	--network=sepolia \
	--log-level=debug \
	--metrics \
	--db-path=./p2p-dbs/node1 \
	--p2p \
	--p2p-peers=/ip4/127.0.0.1/tcp/7777/p2p/12D3KooWLdURCjbp1D7hkXWk6ZVfcMDPtsNnPHuxoTcWXFtvrxGG \
	--p2p-addr=/ip4/0.0.0.0/tcp/7778 \
	--p2p-private-key="8aeffc26c3c371565dbe634c5248ae26f4fa5c33bc8f7328ac95e73fb94eaf263550f02449521f7cf64af17d248c5f170be46c06986a29803124c0819cb8fac3" \
	--metrics-port=9091 \
	--disable-l1-verification

#	--p2p-peers=/ip4/127.0.0.1/tcp/7778/p2p/12D3KooWDQVMmK6cQrfFcWUoFF8Ch5vYegfwiP5Do2SFC2NAXeBk \

node2: juno-cached ## Run a node №2. P2P usage only
	./build/juno \
	--network=sepolia \
	--log-level=debug \
	--db-path=./p2p-dbs/node2 \
	--p2p \
	--p2p-peers=/ip4/127.0.0.1/tcp/7777/p2p/12D3KooWLdURCjbp1D7hkXWk6ZVfcMDPtsNnPHuxoTcWXFtvrxGG \
	--p2p-private-key="2d87e1d1c9d8dda1cf9a662de1978d2cd0b96e6ba390c75ded87c6c4fab657057fa782ae5977c3bd02d58281dccd16f2c26990d1f6c22f818a84edac97957348" \
	--metrics-port=9092 \
	--disable-l1-verification

node3: juno-cached ## Run a node №3. P2P usage only
	./build/juno \
	--network=sepolia \
	--log-level=debug \
	--db-path=./p2p-dbs/node3 \
	--p2p \
	--p2p-peers=/ip4/127.0.0.1/tcp/7777/p2p/12D3KooWLdURCjbp1D7hkXWk6ZVfcMDPtsNnPHuxoTcWXFtvrxGG \
	--p2p-private-key="54a695e2a5d5717d5ba8730efcafe6f17251a1955733cffc55a4085fbf7f5d2c1b4009314092069ef7ca9b364ce3eb3072531c64dfb2799c6bad76720a5bdff0" \
	--metrics-port=9093 \
	--disable-l1-verification

pathfinder: juno-cached ## Run a node to sync from pathfinder feedernode. P2P usage only
	./build/juno \
	--network=sepolia \
	--log-level=debug \
	--db-path=./p2p-dbs/node-pathfinder \
	--p2p \
	--p2p-peers=/ip4/127.0.0.1/tcp/8888/p2p/12D3KooWF1JrZWQoBiBSjsFSuLbDiDvqcmJQRLaFQLmpVkHA9duk \
	--p2p-private-key="54a695e2a5d5717d5ba8730efcafe6f17251a1955733cffc55a4085fbf7f5d2c1b4009314092069ef7ca9b364ce3eb3072531c64dfb2799c6bad76720a5bdff0" \
	--metrics-port=9094 \
	--disable-l1-verification

test-fuzz: ## Run fuzzing script
	./scripts/fuzz_all.sh
