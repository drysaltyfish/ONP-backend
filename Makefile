PYTHON ?= python3

.PHONY: help spec harness conventions history milestone-check fmt fmt-check mod-check vet lint test test-race perf cover ci image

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

milestone-check: spec harness conventions history fmt-check mod-check vet

fmt:
	go fmt ./...

fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "$$out"; echo "gofmt: 以上文件需要格式化（make fmt）"; exit 1; fi

mod-check:
	go mod tidy -diff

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
	ONP_PERF=1 go test ./internal/search -run 'P95' -count=1 -v
	go test ./internal/io -run '^$$' -bench BenchmarkImport50k -benchtime=1x
	go test ./internal/crdt -run '^$$' -bench BenchmarkCRDTMerge -benchtime=1x
	go test ./internal/views -run '^$$' -bench BenchmarkViewGrouped100k -benchtime=1x

cover:
	go tool cover -func=coverage.out | tail -1

ci: spec harness conventions fmt-check mod-check vet test-race

image:
	docker build -t onp-backend:dev .