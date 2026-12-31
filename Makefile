.PHONY: all build clean test test-integration lint fmt vet install help

# Binary names
DAEMON_BINARY := arvm
CLI_BINARY := arvmctl

# Build info
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
BUILD_DATE := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")

# Go settings
GOFLAGS := -trimpath
LDFLAGS := -ldflags "-s -w \
	-X github.com/josegonzalez/actions-runner-vm/pkg/version.Version=$(VERSION) \
	-X github.com/josegonzalez/actions-runner-vm/pkg/version.Commit=$(COMMIT) \
	-X github.com/josegonzalez/actions-runner-vm/pkg/version.BuildDate=$(BUILD_DATE)"

# Output directory
BUILD_DIR := bin

all: build

build: $(BUILD_DIR)/$(DAEMON_BINARY) $(BUILD_DIR)/$(CLI_BINARY)

$(BUILD_DIR)/$(DAEMON_BINARY): $(shell find . -name '*.go' -type f)
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 go build $(GOFLAGS) $(LDFLAGS) -o $@ ./cmd/arvm

$(BUILD_DIR)/$(CLI_BINARY): $(shell find . -name '*.go' -type f)
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 go build $(GOFLAGS) $(LDFLAGS) -o $@ ./cmd/arvmctl

install: build
	cp $(BUILD_DIR)/$(DAEMON_BINARY) $(GOPATH)/bin/
	cp $(BUILD_DIR)/$(CLI_BINARY) $(GOPATH)/bin/

clean:
	rm -rf $(BUILD_DIR)
	go clean

test:
	go test -race -cover ./...

# Creates real instances; tests skip unless their ARVM_FC_* or ARVM_IT_* variables are set
INTEGRATION_BACKENDS := docker firecracker gitea incus lxd user
test-integration:
	@mkdir -p $(BUILD_DIR)/integration
	@for pkg in $(INTEGRATION_BACKENDS); do \
		case $$pkg in gitea) dir=server ;; user) dir=runner ;; *) dir=backend/$$pkg ;; esac; \
		go test -c -tags integration -o $(BUILD_DIR)/integration/$$pkg.test ./internal/$$dir/ || exit 1; \
		sudo -E env "PATH=$$PATH" $(BUILD_DIR)/integration/$$pkg.test -test.v -test.run Integration -test.timeout 30m || exit 1; \
	done

test-verbose:
	go test -race -cover -v ./...

# As in CI. The integration tests only build for Linux
lint:
	GOOS=linux golangci-lint run ./...

fmt:
	go fmt ./...

vet:
	go vet ./...

mod-tidy:
	go mod tidy

mod-download:
	go mod download

generate:
	go generate ./...

# Development helpers
dev-daemon: build
	./$(BUILD_DIR)/$(DAEMON_BINARY) serve --config configs/config.example.yaml

dev-cli: build
	./$(BUILD_DIR)/$(CLI_BINARY)

# Docker/Container builds (for future use)
docker-build:
	docker build -t actions-runner-vm:$(VERSION) .

help:
	@echo "Available targets:"
	@echo "  all          - Build all binaries (default)"
	@echo "  build        - Build daemon and CLI"
	@echo "  install      - Install binaries to GOPATH/bin"
	@echo "  clean        - Remove build artifacts"
	@echo "  test         - Run tests with race detection"
	@echo "  test-verbose - Run tests with verbose output"
	@echo "  test-integration - Run integration tests (Linux, sudo)"
	@echo "  lint         - Run golangci-lint"
	@echo "  fmt          - Format code"
	@echo "  vet          - Run go vet"
	@echo "  mod-tidy     - Tidy go modules"
	@echo "  mod-download - Download dependencies"
	@echo "  generate     - Run go generate"
	@echo "  help         - Show this help"
