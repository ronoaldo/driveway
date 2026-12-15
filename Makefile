VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(DATE)

.PHONY: all build build-emulator test test-e2e test-all qa-test vet fmt fmt-check ci release-check hooks clean release-snapshot qa-local qa-up qa-down qa-reset

COMPOSE ?= $(shell if command -v podman >/dev/null 2>&1 && podman compose version >/dev/null 2>&1; then echo "podman compose"; elif command -v podman-compose >/dev/null 2>&1; then echo "podman-compose"; elif command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then echo "docker compose"; fi)

all: vet test build

build:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/driveway ./cmd/driveway

build-emulator:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o bin/drive-emulator ./cmd/drive-emulator

vet:
	go vet ./...

fmt:
	gofmt -w .

fmt-check:
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

ci: fmt-check vet test-all qa-test build build-emulator

release-check: ci release-snapshot

hooks:
	@mkdir -p .git/hooks
	@ln -sf ../../.githooks/pre-commit .git/hooks/pre-commit
	@chmod +x .githooks/pre-commit
	@echo "Hook pre-commit instalado em .git/hooks/pre-commit"

test:
	go test -race -count=1 ./internal/...

test-e2e:
	go test -v -race -count=1 ./e2e/...

test-all:
	go test -race -count=1 ./...

qa-local:
	./scripts/qa-local.sh

qa-up:
	@test -n "$(COMPOSE)" || { echo "Error: podman compose, podman-compose, or docker compose is required" >&2; exit 1; }
	mkdir -p qa/sync qa/data/emulator qa/data/driveway
	$(COMPOSE) -f compose.yaml up -d --build

qa-down:
	@test -n "$(COMPOSE)" || { echo "Error: podman compose, podman-compose, or docker compose is required" >&2; exit 1; }
	$(COMPOSE) -f compose.yaml down

qa-reset:
	@if [ -n "$(COMPOSE)" ]; then $(COMPOSE) -f compose.yaml down --remove-orphans || true; fi
	rm -rf qa/sync qa/data/emulator qa/data/driveway
	mkdir -p qa/sync qa/data/emulator qa/data/driveway

qa-test:
	go test -v -race -count=1 -tags=qa ./e2e/...

release-snapshot:
	goreleaser release --snapshot --clean

clean:
	rm -rf bin dist
