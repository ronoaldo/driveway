VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(DATE)

.PHONY: all build test test-e2e vet clean release-snapshot

all: vet test build

build:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/driveway ./cmd/driveway

vet:
	go vet ./...

test:
	go test -race -count=1 ./internal/...

test-e2e:
	go test -v -race -count=1 ./e2e/...

test-all:
	go test -race -count=1 ./...

release-snapshot:
	goreleaser release --snapshot --clean

clean:
	rm -rf bin dist
