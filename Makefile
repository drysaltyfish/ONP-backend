PYTHON ?= python3

.PHONY: help spec harness conventions history milestone-check fmt fmt-check mod-check vet deadcode lint test test-race gate perf cover ci image

help:
	@grep -E '^[a-zA-Z_-]+:' $(MAKEFILE_LIST) | awk -F: '{printf "%-14s\n", $$1}'

spec:
	$(PYTHON) scripts/validate_openapi.py

harness:
	go run ./scripts/harnessmetrics

history:
	bash scripts/flatten-history.sh --check

# 约定门禁 + 棘轮守卫。第二个脚本读父提交比较五个冻结基线，只允许不升高；
# 因此 CI 的 conventions 步骤需要能读到 HEAD^（fetch-depth: 2）。
conventions:
	$(PYTHON) scripts/check_conventions.py
	$(PYTHON) scripts/check_ratchets.py

milestone-check: spec harness conventions history fmt-check mod-check vet deadcode test

fmt:
	go fmt ./...

fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "$$out"; echo "gofmt: 以上文件需要格式化（make fmt）"; exit 1; fi

mod-check:
	go mod tidy -diff

vet:
	go vet ./...

# 全程序不可达代码：x/tools deadcode 从 main 与测试二进制出发做 RTA，能发现
# 「A 调用 B，但 A 本身不可达」；go vet 与 staticcheck 只看单个函数（SA4020 只覆盖
# 类型 switch 的不可达分支）。版本、白名单与分类规则只在 scripts/deadcode.py /
# scripts/deadcode-allow.txt 一处，流程见 docs/agents/dead-code.md。
deadcode:
	$(PYTHON) scripts/deadcode.py

# 版本由 CI 的 lint job 钉住（golangci-lint v2.5.0，spec D13），CI 与本地跑
# 同一条 recipe（CI 直接 make lint），参数只有这里一处。本地安装同一版本：
#   GOTOOLCHAIN=go1.25.5 go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.5.0
# GOTOOLCHAIN=go1.25.5 不是 install 的选项而是整条命令的前提：本机 Go 1.27 产出的
# export data 超出 v2.5.0 内置 x/tools 的解析范围，钉回 go.mod 声明的 1.25.5 才能跑。
# 规则集见 .golangci.yml（v2 格式；六个 linter 与 v1 相同，staticcheck 显式钉 SA*）。
lint:
	golangci-lint run --timeout=10m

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

# 合并门禁：没有 .gate/last-green 就跑全量，有就只测自那以后改过的包。
# 合并前必跑（docs/agents/agent-delegation.md 的合并协议）；本机无 make 时
# 执行同一行：bash scripts/gate.sh。
gate:
	bash scripts/gate.sh

perf:
	ONP_PERF=1 go test ./internal/query -run 'P95' -count=1 -v
	ONP_PERF=1 go test ./internal/search -run 'P95' -count=1 -v
	go test ./internal/io -run '^$$' -bench BenchmarkImport50k -benchtime=1x
	go test ./internal/crdt -run '^$$' -bench BenchmarkCRDTMerge -benchtime=1x
	go test ./internal/views -run '^$$' -bench BenchmarkViewGrouped100k -benchtime=1x

cover:
	go tool cover -func=coverage.out | tail -1

# 与 ci.yml 的 job 集合一致：spec / test / milestone / history / lint / image。
# lint 不在 ci 里，因为它需要本地安装 golangci-lint（版本见上）；CI 的 lint job 单独跑。
ci: spec harness conventions history fmt-check mod-check vet deadcode test-race

image:
	docker build -t onp-backend:dev .