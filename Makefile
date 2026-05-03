.PHONY: all fmt vet test lint cover build build-aarch64 clean

BINARY      := demod1090
PKG         := ./...
COVERPROFILE := coverage.out

all: fmt vet test

fmt:
	go fmt $(PKG)

vet:
	go vet $(PKG)

test:
	go test -race -cover -coverprofile=$(COVERPROFILE) $(PKG)

cover: test
	go tool cover -html=$(COVERPROFILE) -o coverage.html

lint:
	golangci-lint run $(PKG)

build:
	go build -o $(BINARY) ./cmd/demod1090

build-aarch64:
	env GOOS=linux GOARCH=arm64 go build -o $(BINARY)-aarch64 ./cmd/demod1090

clean:
	rm -f $(BINARY) $(BINARY)-aarch64 $(COVERPROFILE) coverage.html
