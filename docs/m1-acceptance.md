# M1 验收记录

本文件记录 M1「数据内核与实时协同」在 `m1-integration` 分支上的实现与验证结果，供部署与后续里程碑对照。

## 范围

工单 01–12 全部落地：运行时基座、身份与租户、授权策略、配置/限额/开关/限流、审计与告警、应用/表/字段、记录写入、查询与分页、表格视图、实时协同、单向关联字段、端到端验收。

## 运行环境

- Go 1.25（依赖的 Go 指令要求；CI 与 Dockerfile 已对齐）
- PostgreSQL 16
- 测试统一使用 embedded-postgres，生产通过 `DATABASE_URL` 连接外部 PostgreSQL
- 配置入口见 `.env.example`；单机启动：`docker compose up -d`

## 测试证据

| 项 | 结果 |
|---|---|
| `go vet ./...` | 通过 |
| `gofmt -l .` | 无输出 |
| `go test ./... -count=1 -timeout 30m` | 全部通过（24 个有测试的包；共 26 个包，2 个无测试文件：`cmd/onp`、`platform/reqctx`） |
| `python scripts/validate_openapi.py` | 通过（paths=107 operations=158 schemas=44 refs=358） |
| 总覆盖率 | 沿用 CI 的 76.0% statements（各领域包 72.9%–84.5%）；本地未重跑，以 CI 的 -coverprofile 结果为准 |
| 端到端 | 登录 → 建租户/用户/组 → 应用/表/字段 → 记录 → 默认视图取数 → 管理面 → 双 WebSocket 客户端同表收敛（`internal/app/wiring_test.go`） |
| 测试数据库 | 每个测试包 `testutil.Main` 启动临时 embedded-postgres，每个测试建独立库并清理 |

## 性能基准（本机 Windows，单实例，embedded PostgreSQL）

| 场景 | 结果 | 目标 |
|---|---|---|
| 10 万行列表查询 | 19.1 ms/op | ≤ 200 ms |
| 嵌套筛选查询 | 22.5 ms/op | ≤ 200 ms |
| 游标翻页 | 2.1 ms/op | — |
| 创建记录（HTTP 全路径） | 4.8 ms/op | ≤ 100 ms（含广播） |
| 更新记录含广播 | 2.0 ms/op | ≤ 100 ms |
| 协同扇出广播（50 订阅者） | 5.3 µs/op | 端到端可见 ≤ 150 ms |
| 断线补齐 1 万条 | 65 ms/op | ≤ 1 s |
| 权限缓存命中 | 3.4 µs/op | ≤ 5 ms |

基准命令示例：

```bash
go test ./internal/query -run '^$' -bench 'BenchmarkRecordList100k|BenchmarkRecordQueryNested|BenchmarkCursorPage' -benchtime 3x
go test ./internal/records -run '^$' -bench 'BenchmarkRecordCreate|BenchmarkRecordUpdateWithBroadcast' -benchtime 3x
go test ./internal/collab -run '^$' -bench 'BenchmarkCollabBroadcast|BenchmarkResume10k' -benchtime 3x
go test ./internal/policy -run '^$' -bench BenchmarkDecideCacheHit -benchtime 1x
```

## 已实现的能力边界

- 认证：本地登录、access/refresh 轮换、重放吊销、注销、账号锁定、禁用即时失效、租户挂起、平台管理员引导。
- 授权：系统/自定义角色、用户与组绑定、应用→表→视图继承、行谓词、字段读写裁剪、5 秒兜底 + 通知即时失效。
- 数据模型：应用/表/字段生命周期、14 类字段、主字段、类型白名单转换、删除字段归档与恢复、表达式索引、字段计数、限额。
- 记录：单条/批量/干跑、乐观锁、系统字段、自动编号、唯一、软删除与恢复、逐单元格操作、序号无空洞、审计同事务。
- 查询：嵌套 DSL、类型算子、行谓词强制注入、字段裁剪、3 键排序、offset/cursor、签名游标、只读快照入口。
- 视图：grid 视图、默认视图、筛选/排序/字段显隐与列宽、个人视图、复制、最后视图保护、删除字段告警、权限交集。
- 协同：WebSocket 握手、hello、逐单元格广播、LWW/段落三段合并、幂等 op、断线补齐与快照、presence/cursor、背压、撤权关闭。
- 平台：配置热更新/版本回滚、功能开关、限额与用量、限流、审计查询/同步 CSV 导出、告警聚合、健康检查。
- 关联字段：link 类型注册、目标表/记录校验、悬空摘要、批量 label 补齐、筛选。

## 已知限制

- 协同广播为单实例进程内实现；多实例需要替换 Publisher（resume 仍可兜底）。
- 文本合并为段落级，不是字符级 CRDT；超长文本降级为整块替换。
- 视图分组、共享、表单、看板/日历/甘特、评论/历史、导入导出、工作流、仪表盘、AI、页面、OIDC 属于 M2–M5，未实现。
- 本地 Windows 已装 gcc（MSYS2，D:\Programs\msys2\ucrt64\bin）：把该目录加入 PATH 后 `make test-race` 可本地运行；Docker 守护进程在开发机未启动，镜像构建仍由 CI 验证。
- 审计/告警清理开关是纵深防御，生产应分离应用与迁移数据库账号。
- 限流为进程内，多实例为实例数倍。
- 审计导出仅同步 CSV（`GET /v1/admin/audit/export`）；异步导出任务 `POST /v1/admin/audit/exports` 依赖 M2 任务框架，未实现（F-PLT-005 因此记为 M2）。

## 重构（refactor-01…06）

M1 之后在同一分支线上完成六组行为保持型重构，验收与决策见 `docs/adr/0006`、`0007` 与 `docs/agents/`：

- refactor-01 HTTP 处理帧：JSON handler 统一返回 `httpx.Result` 并由 `httpx.Endpoint` 渲染；错误唯一写出点 `errs.Write`；`Retry-After` 由 `errs.Error.Header` 承载；解码统一 `httpx.Decode/DecodeOptional`（`UseNumber`）；路径参数统一 `httpx.PathParam`。`fail()` 与 `xIDOf` 全部删除。
- refactor-02 持久化：事务统一 `db.InTx`，单行/列表读取经 `db.One`/`db.Collect`，唯一约束经 `db.UniqueViolation`；`Querier` 收敛到 `db`；`errs.Internal(err)` 全仓从 336 处降到 17 处且均为非数据库来源（白名单见 `docs/agents/persistence.md`）。
- refactor-03 测试装配：服务装配唯一来源 `app.Build`，测试统一 `testutil.NewStack`/`NewStackWith`；各包 `X-Test-*` 中间件与自建 `newServer` 副本删除（identity 的时钟/哈希注入与 collab 的连接生命周期按 spec 豁免，见 `docs/agents/test-harness.md`）。
- refactor-04 路由表：各切片 `Routes() []httpx.Route` 是挂载与公开路径的唯一事实来源；`internal/app/routes_test.go` 用规范化 method+path 做双向差集门禁；openapi 每个 operation 带 `x-milestone`，未挂载者带 `x-reason`。
- refactor-05 构造默认值：`clock.Or`/`idgen.Or`/`ports.AuditOr` 收敛默认实现；审计写入收敛到 `ports.Auditor`；`clock.System{}` 与 `idgen.NewULID()` 的直接调用归零。
- refactor-06 分页：`pagination.Offset`/`Keyset`/`ForBoth` 三个入口 + `Page[T]` 统一响应；offset-only 资源收到 cursor 返回 422 `pagination.cursor_unsupported`；query 与 audit 共用 HMAC `pagination.Codec`（audit 旧无签名游标失效一次，属预期破坏性变更）；openapi 每个列表 operation 带 `x-pagination`。

## 收尾

- 稳定术语已补 `GLOSSARY.md`，架构决策补 `docs/adr/0003`–`0005`。
- 已按 `docs/agents/issue-tracker.md` 清理 `.scratch/m1-core/`（规格与工单过程文档），稳定结论沉淀在 `GLOSSARY.md`、`docs/adr/` 与 `docs/agents/`。
