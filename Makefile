.PHONY: all fmt vet test test-integration lint cover build build-aarch64 clean

BINARY      := demod1090
PKG         := ./...
COVERPROFILE := coverage.out

# VERSION is derived from the nearest reachable tag, with -dirty when
# the worktree has uncommitted changes. Override on the command line
# (make build VERSION=v1.2.3-rc1) for one-off release builds. Falls
# back to "dev" outside a git checkout or before the first tag.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

all: fmt vet test

fmt:
	go fmt $(PKG)

vet:
	go vet $(PKG)

test:
	go test -race -cover -coverprofile=$(COVERPROFILE) $(PKG)

test-integration:
	go test -race -tags integration $(PKG)

cover: test
	go tool cover -html=$(COVERPROFILE) -o coverage.html

lint:
	golangci-lint run $(PKG)

build:
	go build -ldflags '$(LDFLAGS)' -o $(BINARY) ./cmd/demod1090

build-aarch64:
	env GOOS=linux GOARCH=arm64 go build -ldflags '$(LDFLAGS)' -o $(BINARY)-aarch64 ./cmd/demod1090

clean:
	rm -f $(BINARY) $(BINARY)-aarch64 $(COVERPROFILE) coverage.html
