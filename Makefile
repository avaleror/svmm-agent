# The version the agent reports: the file VERSION. Set VERSION=1.2.3 to override.
VERSION ?= $(shell cat VERSION 2>/dev/null || echo dev)
LDFLAGS := -X github.com/virtmm/svmm-agent/internal/agent.Version=$(VERSION)

.PHONY: build test lint
build:
	go build -ldflags "$(LDFLAGS)" -o bin/svmm-agent ./cmd/svmm-agent
	go build -ldflags "$(LDFLAGS)" -o bin/svmm-fake-agent ./cmd/svmm-fake-agent

test:
	go test -race -cover ./...

lint:
	@files="$$(gofmt -l .)"; if [ -n "$$files" ]; then echo "gofmt needed on:"; echo "$$files"; exit 1; fi
	go vet ./...
