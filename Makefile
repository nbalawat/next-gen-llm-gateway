# Pin to the brew Go (1.22+) ahead of any system /usr/local/go on PATH.
export PATH := /usr/local/bin:$(PATH)
GO ?= go

PKGS := ./...

.PHONY: all build test test-race vet fmt tidy clean up down demo-chat lint

all: vet test build

build:
	$(GO) build -o bin/llm-gateway ./cmd/llm-gateway
	$(GO) build -o bin/mcp-gateway ./cmd/mcp-gateway

test:
	$(GO) test -count=1 $(PKGS)

test-race:
	$(GO) test -race -count=1 $(PKGS)

vet:
	$(GO) vet $(PKGS)

fmt:
	$(GO) fmt $(PKGS)

tidy:
	$(GO) mod tidy

clean:
	rm -rf bin/

up:
	docker compose -f deploy/compose/docker-compose.yaml up -d --build

down:
	docker compose -f deploy/compose/docker-compose.yaml down

demo-chat: build
	./scripts/demo-chat.sh

lint: vet
	@echo "Lint OK (vet only; add golangci-lint in CI)."
