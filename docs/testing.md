# 测试策略

本仓库的测试分四层。CI 每次提交跑规格校验、单元测试与集成测试（测试进程内起 embedded-postgres）；契约层目前是各包的点状断言，路由与规格的双向差集按 ADR-0006 落地后转为强制门禁。

| 层 | 范围 | 工具 | 门禁 |
|---|---|---|---|
| 规格校验 | `docs/api/openapi.yaml` 语法、`$ref` 完整性、操作完整性 | `scripts/validate_openapi.py` | 必须通过 |
| 单元测试 | 纯函数：DSL→SQL 编译、字段校验、权限判定、合并算法 | `go test` | 必须通过，覆盖率 ≥ 70% |
| 集成测试 | 真实 PostgreSQL：事务、约束、迁移、行级权限、协同序号 | `go test`（每包 TestMain 起 embedded-postgres） | 必须通过 |
| 契约测试 | 挂载路由与 `docs/api/openapi.yaml` 的双向差集 | `internal/app` 的差集用例 + `scripts/validate_openapi.py` | 落地后强制（ADR-0006） |

## 约定

- 测试文件与被测代码同包，命名 `*_test.go`；全部测试共用一个测试二进制，不使用构建标签。
- 集成测试必须自建数据（唯一 tenant），结束清理；禁止依赖共享数据库状态。
- 时间、随机数、ID 生成通过注入的接口获取，测试中用固定实现，保证可重放。
- 协同相关的测试至少覆盖：并发写入同一单元格、断线后 `since=seq` 补齐、序号无空洞。
- 权限相关测试必须包含「越权访问被拒绝」与「字段裁剪不泄露存在性」两类反向用例。

## 测试数据库（embedded-postgres）

- 所有测试（单元、集成、契约）统一使用 `github.com/fergusstrange/embedded-postgres` 在测试进程内启动临时 PostgreSQL；不得依赖外部数据库、共享测试库或 CI 预置实例。
- 生产与部署仍通过 `DATABASE_URL` 连接外部 PostgreSQL；docker-compose 用于本地运行、冒烟与演示，不作为测试依赖。
- 测试 helper 负责：缓存已下载的二进制、随机端口、每个测试包独立实例与数据库、结束后关闭并清理数据目录；测试失败时保留日志便于复现。
- 集成测试仍需自建唯一租户数据并在结束清理；不得依赖实例间共享状态。

## 本地运行

```bash
make spec          # 校验 OpenAPI
make fmt-check     # gofmt -l 必须为空（CI 同款）
make mod-check     # go mod tidy -diff 必须为空（CI 同款）
make test          # 全部测试（进程内 embedded-postgres）
make test-race     # 竞态检测，需要 gcc
```

Windows 下 `make test-race` 需要先把 gcc 放进 PATH，例如 MSYS2 装在 D:/Programs/msys2 时：

```bash
export PATH="/d/Programs/msys2/ucrt64/bin:$PATH"
CGO_ENABLED=1 go test -race ./internal/...
```

## 覆盖率门禁

CI 用 `go tool cover` 汇总，低于 70% 失败；新增包不得低于 60%，否则在 PR 中说明原因。

## 基准与性能

记录查询、权限判定、协同广播三类路径必须有 `Benchmark*`；性能目标见 `FEATURES.md` §6.2，回归超过 20% 视为失败并需说明。

墙钟门限（如 10 万行聚合 p95 ≤ 400 ms）在共享/并行测试环境下不可复现，因此由 `ONP_PERF=1` 显式开启：

```bash
make perf
# = ONP_PERF=1 go test ./internal/query  -run 'P95' -count=1 -v
#   ONP_PERF=1 go test ./internal/search -run 'P95' -count=1 -v
#   go test ./internal/io    -run '^$' -bench BenchmarkImport50k -benchtime=1x
#   go test ./internal/crdt  -run '^$' -bench BenchmarkCRDTMerge -benchtime=1x
#   go test ./internal/views -run '^$' -bench BenchmarkViewGrouped100k -benchtime=1x
```

普通 `go test ./...` 会跳过墙钟用例（`t.Skip` 会在输出里说明原因），避免把机器负载当成回归；CI 与 milestone 收尾在安静环境跑 `make perf` 并把数字写进验收记录。新增性能用例请沿用同一开关。

**不要在后台测试运行期间合并分支或切换工作树**：M2 收口时出现过一次「测试编译时工作树被合并」的半状态采样，`TestRoutes` 报出并不存在的路由差集。合并前先用 `job_output` 收掉后台测试，或等它结束。