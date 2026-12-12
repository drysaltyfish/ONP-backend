# 架构（ARCHITECTURE）

本文件回答“系统由什么组成、请求怎么流动、关键取舍在哪”。面向准备深入使用或贡献的人；入门与运行请看 [README.md](README.md)，产品契约看 [FEATURES.md](FEATURES.md)。

## 1. 定位与约束

- 单一 Go 二进制 + PostgreSQL 16；无独立消息队列、无缓存服务、无前端。
- 服务端权威：所有写入、权限判定、序号推进都在服务端与同一事务内完成。
- 多租户：`tenant_id` 是数据与权限的硬边界；平台管理员可跨租户，但写入仍留审计。
- M1 交付数据内核与实时协同，M2 交付呈现与协作（多视图、评论与历史、数据进出、关系与检索、字符级 CRDT）；工作流、仪表盘、AI、页面、OIDC 等见 [FEATURES.md](FEATURES.md) 的里程碑矩阵。

## 2. 技术栈

| 层 | 选择 | 说明 |
|---|---|---|
| 语言 | Go 1.25 | 单二进制、标准库 HTTP、无框架 ORM |
| HTTP | chi v5 | 路由 + 中间件；路由表由各切片 `Routes()` 汇总 |
| 数据库 | PostgreSQL 16 | 事务、JSONB、`LISTEN/NOTIFY`、b-tree/GIN 索引 |
| 驱动 | pgx v5 | 直接 SQL，事务用 `pgx.Tx` |
| 协同 | gorilla/websocket | 单实例广播；事件总线用 `LISTEN/NOTIFY` |
| 认证 | JWT + bcrypt | access/refresh 轮换、重放吊销、授权纪元 |
| 可观测 | log/slog | 结构化 JSON 日志 + request_id + 告警事件 |
| 文本协同 | reearth/ygo（仅 `crdt`） | Yjs V1/V2 update 线格式，纯 Go 无 CGO |
| 分词 | go-ego/gse + PG `simple` tsvector | 中文分词在 Go 侧，索引是 `to_tsvector('simple', tokens)` 的 GIN 表达式索引 |
| 表格文件 | xuri/excelize v2 | 流式读写；数字与日期保持原生类型 |
| 任务 | 自建 `platform/jobs` | worker 池 + 租约 + 本地磁盘产物，无外部队列 |
| 测试 | embedded-postgres | 每个测试进程内起临时库，无外部依赖 |

## 3. 运行时装配

```text
cmd/onp/main.go
  └─ app.Run()
       ├─ config.Load()                    环境变量 → Config
       ├─ db.Open(ctx, DATABASE_URL)       连接池（20 连接）
       ├─ db.Migrate(ctx, pool)            迁移随启动执行（失败不退出，readiness 503）
       ├─ app.Build(ctx, app.Deps{...})    唯一装配根：服务、事件总线、审计、认证器、路由表
       ├─ Bus.Start / Audit.Start / Config.Start
       ├─ Jobs.Start                        任务 worker 池 + 租约维护
       ├─ 后台循环                          数据保留清理、关系边修复、操作日志清理（每日）
       ├─ identity.Bootstrap(...)          幂等创建平台管理员
       ├─ server.New(server.Deps{...})     中间件链 + /v1 路由 + 探针
       ├─ ListenAndServe
       └─ 优雅停机：collab.Close() → srv.Shutdown(30s)
```

- 装配只有一个来源：`app.Build`（测试用 `testutil.NewStack` 调同一个函数）。
- `app.Runtime` 暴露各服务、`Bus`、`Authenticator`、`Mount`/`Routes`；`Close()` 只收回自己创建的资源，不关连接池。
- 路由表是单一事实来源：每个切片 `Routes() []httpx.Route`，`app` 用同一张表生成 chi 挂载与公开路径；规格侧由 `internal/app/routes_test.go` 做双向差集（见 [ADR-0006](docs/adr/0006-route-registry-source-of-truth.md)）。

## 4. 请求流水线

```text
请求
 ├─ httpx.RequestID        生成/透传 X-Request-Id，写入 reqctx
 ├─ httpx.Recover          panic → 500 信封 + 告警
 ├─ httpx.AccessLog        一条结构化访问日志（状态、耗时、租户、用户）
 ├─ httpx.Timeout          请求级超时（WebSocket 排除）
 ├─ httpx.BodyLimit        写请求体积上限
 ├─ httpx.RequireJSON      写请求 Content-Type 校验
 ├─ server.authMiddleware  Bearer 校验（公开路径跳过：login/refresh/collab）
 ├─ configsvc.RateLimit    租户/用户限流
 ├─ idempotency.Middleware Idempotency-Key（24h 内返回首次结果）
 ├─ 路由表 → httpx.Endpoint(handler)
 │    ├─ httpx.Decode / DecodeOptional（UseNumber，精确数字）
 │    ├─ service 方法（业务校验、权限判定）
 │    ├─ store → db.InTx/One/Collect（事务、错误分类）
 │    ├─ ports.Auditor.Record（与业务同事务）
 │    └─ httpx.Result{Status, Body} 或 error
 └─ errs.Write             唯一错误写出点：{error:{code,message,request_id,details}}
```

协同通道（`GET /v1/collab`）走单独的 WebSocket 生命周期，不套请求超时；握手自行认证。

**两个白名单例外**（登记在 [routes.md](docs/api/routes.md) 与 [http-layer](docs/agents/http-layer.md)）：

- `POST /v1/tables/{table_id}/imports` 是 multipart：挂独立子路由、跳过 `RequireJSON`，但认证、授权、限流、租户判定与体积上限（`limit.import_file_bytes`）照旧；解码由 io 切片自己做。
- `GET /v1/artifacts/{artifact_id}/content` 是流式下载：鉴权与租户/归属校验在写第一个字节之前完成，之后直接流式复制，不经过 JSON 信封。

**异步分支**：导入、导出、表级恢复、搜索重建、审计异步导出都先落一条 `jobs` 记录并返回 202，worker 从租约队列里取；进度、取消、重试、过期与产物下载只有一套端点（`/v1/jobs/*`、`/v1/artifacts/*`）。

## 5. 模块职责

| 包 | 职责 | 关键不变量 |
|---|---|---|
| `internal/identity` | 用户、租户、组、会话、令牌 | access/refresh 轮换；禁用/改密即时失效（授权纪元） |
| `internal/policy` | 角色、绑定、授权判定、字段裁剪、行谓词 | 判定全部服务端；拒绝返回 403；5 秒兜底缓存 + 变更失效 |
| `internal/configsvc` | 配置热更新、限额、功能开关、限流 | 全局（无租户）写入必须允许无租户审计 |
| `internal/data` | 应用、表、字段、主字段与系统字段 | 建表自动生成主字段与默认视图；字段删除可恢复 |
| `internal/records` | 记录写入、批量、逐单元格、序号与广播 | 表序号单调无空洞；审计同事务；乐观锁 `version` |
| `internal/query` | 读取、筛选 DSL、排序、分页、字段裁剪 | 行谓词强制注入；只读快照入口 |
| `internal/views` | 视图定义与视图取数 | 每表至少一个视图；权限与字段可见集取交集 |
| `internal/collab` | WebSocket 会话、广播、合并、补齐、presence、视图配置帧 | 服务端权威；背压可丢弃并告警 |
| `internal/crdt` | 单元格级 Yjs 文档封装（ygo） | 一个 `(record, field)` 一个文档；渲染文本写入 `records.data` |
| `internal/comments` | 评论、回复串、解决标记、软删、@提及 | 客户端不可自增评论数；提及不越权 |
| `internal/notifications` | 通知收件箱与已读 | 只投递给对目标有读权限的主体 |
| `internal/io` | CSV/JSON/xlsx 导入导出、干跑报告、任务适配 | 导入整次单事务；导出走视图 mask 与行谓词 |
| `internal/search` | 分词、索引、模型自检与重建 | 索引只从渲染文本派生；模型不一致 409 |
| `internal/link` | 关联字段（单向/双向）、双向镜像、查找引用、边表修复 | 边表是关系事实源；jsonb 关联值是它的派生快照；lookup 只一跳、只读 |
| `internal/audit` | 审计写入、告警聚合与持久化 | 审计与业务同事务；action 注册表 + `AllowSystem` |
| `internal/fieldtype` | 字段类型、校验、转换 | 类型白名单；精确小数（UseNumber） |
| `internal/platform/jobs` | 任务状态机、租约、worker 池、产物存储与过期 | 任务状态不代替业务事实；产物路径只由服务端 ID 组成 |
| `internal/platform/*` | httpx、db、errs、pagination、events、idempotency、config、server 等 | 每个能力只有一个入口，见 [docs/agents/](docs/agents/) |

## 6. 数据与存储

- 记录值存在 `records.data` 的 JSONB 中，字段定义独立成行；唯一字段用辅助表保证唯一性（[ADR-0004](docs/adr/0004-unique-field-aux-table.md)）。
- 视图配置（筛选/排序/字段显隐/列宽）存 JSONB；非法成员被忽略并给出 `warnings`。
- 协同操作写入 `operations`，表内 `seq` 单调递增；断线补齐依赖序号与保留窗口。
- 审计 `audit_logs` 只追加；告警 `alerts` 支持聚合与确认。
- 迁移随启动执行，失败时 liveness 仍 200、readiness 503，避免无谓重启。

**M2 新增的存储与事实源**：

| 对象 | 作用 | 事实源/派生 |
|---|---|---|
| `record_links` | 关系边（唯一事实源） | 事实源；`records.data` 的关联值是派生快照（[ADR-0011](docs/adr/0011-record-links-source-of-truth.md)） |
| `text_crdt` + `text_crdt_updates` | 文本快照与增量 | 事实源；`records.data` 的文本是渲染快照（[ADR-0009](docs/adr/0009-character-crdt-with-ygo.md)） |
| `record_search` | 分词后的检索行 + GIN 表达式索引 | 派生（来自渲染文本，[ADR-0013](docs/adr/0013-search-tokenizer-model.md)） |
| `jobs` + `job_artifacts` | 异步任务与产物元数据 | 运维事实（[ADR-0008](docs/adr/0008-async-jobs-and-artifacts.md)） |
| `comments` / `notifications` / `mentions` | 讨论与提及投递 | 业务事实（不进 `operations`、不推进表 `seq`） |
| `view_subjects` / `view_share_tokens` | 视图主体白名单与共享令牌哈希 | 业务事实（令牌只存哈希） |

不变量：表 `seq` 只由记录写入推进；视图配置不写 `operations`；派生数据都能从事实源重建。

更细的模型与写入语义：[docs/data-model.md](docs/data-model.md)、[docs/records.md](docs/records.md)、[docs/queries.md](docs/queries.md)。

## 7. 关键决策（ADR）

| ADR | 决策 |
|---|---|
| [0001](docs/adr/0001-jsonb-record-storage.md) | 记录用 JSONB 存储，字段定义独立 |
| [0002](docs/adr/0002-server-authoritative-collaboration.md) | 协同以服务端为权威，客户端只提交操作意图 |
| [0003](docs/adr/0003-authz-epoch-cache.md) | 授权纪元使缓存与令牌同时失效 |
| [0004](docs/adr/0004-unique-field-aux-table.md) | 唯一字段用辅助表保证唯一性 |
| [0005](docs/adr/0005-signed-keyset-cursor.md) | 游标经 HMAC 签名，绑定表与排序 |
| [0006](docs/adr/0006-route-registry-source-of-truth.md) | 路由注册表是挂载与规格的单一事实来源 |
| [0007](docs/adr/0007-pagination-shape.md) | 分页形态按资源声明，类型上禁止静默忽略 |
| [0008](docs/adr/0008-async-jobs-and-artifacts.md) | 异步任务与产物存储是数据进出的唯一基座 |
| [0009](docs/adr/0009-character-crdt-with-ygo.md) | 字符级协同文本用 ygo，单元格是文档粒度 |
| [0010](docs/adr/0010-lookup-single-hop.md) | 查找引用单跳求值，值不落库 |
| [0011](docs/adr/0011-record-links-source-of-truth.md) | `record_links` 是关系唯一事实源，jsonb 关联值是派生快照 |
| [0012](docs/adr/0012-history-retention-and-restore.md) | 变更历史来自 `operations`，恢复是一次新的写入 |
| [0013](docs/adr/0013-search-tokenizer-model.md) | 全表搜索用 gse 分词 + `simple` tsvector，不依赖扩展 |
| [0014](docs/adr/0014-strategy-and-enforcement-in-one-layer.md) | 策略声明与执行必须在同一层，拒绝第三条判定路径 |
| [0015](docs/adr/0015-table-restore-batching.md) | 表级恢复不分批：单事务原子回滚优先于进度颗粒度 |
| [0016](docs/adr/0016-history-predicate-inversion.md) | 历史完整判据收在单元格级，行谓词改由 query 编译 |
| [0017](docs/adr/0017-record-writability.md) | 记录读响应内联可写性（`can_write` / `fields_writable`），行级按当前值判定、不下发谓词 |

## 8. 工程约定（横切）

| 主题 | 约定 | 文档 |
|---|---|---|
| HTTP 边缘 | JSON handler 返回 `httpx.Result`；显式状态码；唯一错误写出点 | [http-layer](docs/agents/http-layer.md) |
| 持久化 | `db.InTx/One/Collect`；错误分类；审计同事务；`errs.Internal` 白名单 | [persistence](docs/agents/persistence.md) |
| 分页 | `pagination.Offset/Keyset/ForBoth` + `Page[T]`；不支持的形态 422 | [ADR-0007](docs/adr/0007-pagination-shape.md) |
| 测试装配 | `app.Build` + `testutil.NewStack`；harness ratchet | [test-harness](docs/agents/test-harness.md) |
| 历史与文档 | milestone 收尾线性化历史；文档按金字塔更新 | [git-history](docs/agents/git-history.md) · [documentation](docs/agents/documentation.md) |

## 9. 部署拓扑与伸缩

```text
浏览器 / API 客户端 / WebSocket 客户端
        │ HTTPS（反向代理终止 TLS）
        ▼
  onp-backend（单实例）─── PostgreSQL 16
        └── WebSocket / 事件总线（LISTEN/NOTIFY）
```

- 部署方式与升级/备份见 [docs/deployment.md](docs/deployment.md)。
- 单实例限制：协同广播、限流、部分缓存都在进程内；水平扩容需要替换 Publisher 与共享限流/缓存（M2 之后）。
- 健康检查：`/healthz`（存活，迁移失败仍 200）、`/readyz`（依赖就绪）。

## 10. 已知边界

- 协同广播、限流、判定缓存、任务 worker 与产物存储都是单实例实现；水平扩容需要共享发布者、共享限流/缓存与对象存储。
- 字符级 CRDT 只在同一进程内按单元格串行；降级路径（缺基线、状态损坏、与渲染值分歧）回落段落级三段合并并告警。
- 公开表单提交、完整通知中心、工作流、仪表盘、公式引擎、附件字段、AI、页面、OIDC 属 M3–M5。
- 详细清单与验收证据：[docs/m2-acceptance.md](docs/m2-acceptance.md)（M2）、[docs/m1-acceptance.md](docs/m1-acceptance.md)（M1）。

## 11. 代码地图

```text
cmd/onp/                进程入口（仅调用 app.Run）
internal/app/           装配根 Build/Run、路由汇总、端到端用例
internal/platform/      平台层（无业务语义）
  httpx/  db/  errs/  pagination/  events/  idempotency/  server/  config/  reqctx/  ports/
internal/<slice>/       业务切片（identity/policy/data/records/query/views/collab/comments/
                        notifications/io/search/link/crdt/audit/configsvc/fieldtype）
internal/platform/jobs/ 异步任务与产物基座（worker 池、租约、过期）
docs/  scripts/  .github/
```

- 单文件 <1000 行；新增文件优先跟随所在切片的命名与分层。
- 测试与装配约束见 [CONTRIBUTING.md](CONTRIBUTING.md)。
