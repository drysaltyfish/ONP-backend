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

milestone-check: spec harness conventions history fmt-check mod-check vet test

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

# 测试门禁：本地与 CI 共用同一条命令行。CI 的 Test 步骤直接执行 make test-race，
# 不再复制一份 go test 参数（两处参数曾经漂移：本地默认 -p、CI 是 -p 1）。
# 默认门禁不指定 -p —— 默认 -p = GOMAXPROCS，就是「默认并发度」这道门禁本身，
# 不用 -p 1 掩护；并发前提与等待预算见 docs/testing.md「并发前提与等待预算」。
# race 门禁显式 -p 1 -timeout 30m：-race 已把单包耗时放大约 2–10 倍，多包并发
# 再叠一层会让最慢的包撞上超时。
test:
	go test -timeout 30m ./...

test-race:
	go test -race -p 1 -timeout 30m -coverprofile=coverage.out -covermode=atomic ./...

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