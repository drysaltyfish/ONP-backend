PYTHON ?= python3

.PHONY: help spec harness fmt vet lint test test-race cover ci image

help:
	@grep -E '^[a-zA-Z_-]+:' $(MAKEFILE_LIST) | awk -F: '{printf "%-14s\n", $$1}'

spec:
	$(PYTHON) scripts/validate_openapi.py

harness:
	go run ./scripts/harnessmetrics

history:
	bash scripts/flatten-history.sh --check

fmt:
	go fmt ./...

vet:
	go vet ./...

lint:
	golangci-lint run --timeout=5m

test:
	go test ./...

test-race:
	go test -race -coverprofile=coverage.out -covermode=atomic ./...

cover:
	go tool cover -func=coverage.out | tail -1

ci: spec harness vet test-race

image:
	docker build -t onp-backend:dev .