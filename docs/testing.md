# 测试策略

本仓库的测试分四层，CI 每次提交都跑前两层与规格校验；后两层按里程碑逐步补齐。

| 层 | 范围 | 工具 | 门禁 |
|---|---|---|---|
| 规格校验 | `docs/api/openapi.yaml` 语法、`$ref` 完整性、操作完整性 | `scripts/validate_openapi.py` | 必须通过 |
| 单元测试 | 纯函数：DSL→SQL 编译、字段校验、权限判定、合并算法 | `go test` | 必须通过，覆盖率 ≥ 70% |
| 集成测试 | 真实 PostgreSQL：事务、约束、迁移、行级权限、协同序号 | `go test -tags=integration` + CI 的 PG service | 必须通过 |
| 契约测试 | 实现与 OpenAPI 一致（路径/状态码/Schema） | 由 `docs/api/openapi.yaml` 驱动的表驱动用例 | M1 起 |

## 约定

- 测试文件与被测代码同包，命名 `*_test.go`；集成测试加 `//go:build integration` 标签。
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
make test          # 单元测试
DATABASE_URL=postgres://onp:onp@localhost:5432/onp_test?sslmode=disable \
  go test -tags=integration ./...
```

## 覆盖率门禁

CI 用 `go tool cover` 汇总，低于 70% 失败；新增包不得低于 60%，否则在 PR 中说明原因。

## 基准与性能

记录查询、权限判定、协同广播三类路径必须有 `Benchmark*`；性能目标见 `FEATURES.md` §6.2，回归超过 20% 视为失败并需说明。