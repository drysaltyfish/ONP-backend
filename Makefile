PYTHON ?= python3

.PHONY: help spec harness conventions history milestone-check fmt vet lint test test-race perf cover ci image

help:
	@grep -E '^[a-zA-Z_-]+:' $(MAKEFILE_LIST) | awk -F: '{printf "%-14s\n", $$1}'

spec:
	$(PYTHON) scripts/validate_openapi.py

harness:
	go run ./scripts/harnessmetrics

history:
	bash scripts/flatten-history.sh --check

conventions:
	$(PYTHON) scripts/check_conventions.py

milestone-check: spec harness conventions history vet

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

perf:
	ONP_PERF=1 go test ./internal/query -run 'P95' -count=1 -v

cover:
	go tool cover -func=coverage.out | tail -1

ci: spec harness conventions vet test-race

image:
	docker build -t onp-backend:dev .