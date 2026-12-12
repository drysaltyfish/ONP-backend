# 维枢表格 后端功能规格（FEATURES）

- **版本**：0.1（草稿，随里程碑实现持续修订）
- **适用仓库**：`ONP-backend`（Go + PostgreSQL，docker-compose 部署）
- **文档地位**：本文件是本项目**唯一**的功能契约来源；术语以 [GLOSSARY.md](./GLOSSARY.md) 为准，架构决策见 [docs/adr/](./docs/adr/)。
- **不在本文档**：前端视觉与交互细节、商业化定价与套餐、飞书产品对照（对照材料见 `docs/reference/feishu-bitable/`，仅作参考）。

## 0. 阅读指引

| 你想知道 | 去哪看 |
|---|---|
| 这东西到底是什么 | §1 定位 |
| 系统的核心对象与关系 | §3 领域模型 |
| 先做什么、后做什么 | §4 里程碑 |
| 接口怎么调、错误怎么判 | §5 API 约定 + `docs/api/openapi.yaml` |
| 功能逐条验收标准 | §8 起的各能力域 |
| 上限、性能、审计、日志 | §6 非功能与平台约束 |
| 哪些暂时不做 | §7 未排期与明确不做 |

**功能条目格式**：每条功能用固定结构书写——`里程碑`（交付批次）、`行为`（做什么）、`验收`（Given/When/Then）、`API`（端点）、`数据`（涉及实体）、`权限/限额/错误`（越权、上限、失败语义）。功能编号 `F-<域>-NNN` 稳定不变，删除的功能标记为“已废弃”而不复用编号。

**状态标记**：`M1`–`M5` 表示所属里程碑；`未排期` 表示已明确要支持但暂不承诺交付时间；`不做` 表示明确不实现。

---

## 1. 定位

维枢表格是 ONP 平台的核心产品形态：一个可自托管的协作型多维数据平台。它把「结构化数据 + 多视图呈现 + 实时多人协作 + 可视化流程 + 行级权限」放在同一个数据模型里，让业务人员用表的方式搭出自己的系统，而不需要写代码。

**目标用户**：需要一个内部业务系统、但不想采购或开发整套 B 端软件的团队；以及希望数据留在自己机房的组织。

**三条产品边界**：

1. **数据自主**：单机 docker-compose 可完整运行，不依赖任何外部 SaaS。
2. **协作优先**：多人同时编辑是基本能力，不是增值项——这也是 M1 必须先交付协同的原因。
3. **后端可被替换**：所有能力都通过 HTTP API 暴露，前端（Web/桌面/移动）不在本仓库范围内。

---

## 2. 设计原则

这些原则来自项目立项要求，实现时逐条对照：

1. **权限分离**：认证（是谁）与授权（能干什么）解耦；所有资源访问经统一策略层判定，不在 handler 里散写 if。
2. **OIDC 就绪**：M1 用本地账号，但用户模型预留 `external_id`/`idp`；接入 Keycloak 时只替换认证中间件，权限判定层不动。
3. **单文件可读**：单个 Go 文件 200–500 行为宜，硬上限 1000 行；拆分以职责为界，不为凑行数增删代码。
4. **错误分级**：可回退错误 WARN 后回退；不可回退错误 ERROR + 告警事件存档；**禁止静默丢数据**，禁止未捕获 panic 导致进程退出（启动期配置错误除外）。
5. **日志可复现**：每个请求带 `request_id`，关键状态变更记录前后值与操作者，使问题可从日志完整重放。
6. **依赖克制**：优先成熟且活跃的库，但不为一个小功能引入庞大依赖。
7. **配置可热更**：限额、功能开关、Provider 端点走配置表热更新；密钥与连接串走环境变量、重启生效。

---

## 3. 领域模型

实体与关系（术语定义见 `GLOSSARY.md`）：

```mermaid
erDiagram
    TENANT ||--o{ USER : contains
    TENANT ||--o{ GROUP : contains
    GROUP ||--o{ GROUP_MEMBER : has
    USER ||--o{ GROUP_MEMBER : joins
    TENANT ||--o{ APP : owns
    APP ||--o{ TABLE : contains
    APP ||--o{ ROLE : defines
    APP ||--o{ DASHBOARD : contains
    APP ||--o{ WORKFLOW : contains
    APP ||--o{ PAGE : contains
    TABLE ||--o{ FIELD : defines
    TABLE ||--o{ RECORD : stores
    TABLE ||--o{ VIEW : presents
    TABLE ||--o{ COMMENT : discusses
    RECORD ||--o{ OPERATION : emits
    ROLE ||--o{ ROLE_BINDING : grants
    OPERATION }o--|| RECORD : targets
```

**存储布局**（关键决策见 ADR-0001）：记录值集中存放于 `records.data jsonb`，字段定义独立成表；所有写入经服务端串行化并递增表级 `seq`（ADR-0002）。

**核心不变量**：

- 任何记录必属于且仅属于一个应用与其数据表；跨租户引用一律非法。
- 字段的 `type` 决定值校验与合并语义；类型变更必须走显式转换，不允许隐式降级丢数据。
- 每次写入都必须产生一条可审计的协同操作（含操作者、`base_version`、结果）。

---

## 4. 里程碑

按能力纵深切分，每个里程碑交付一个可演示的端到端闭环。

| 里程碑 | 主题 | 完成判据（可演示） | 主要能力域 |
|---|---|---|---|
| **M1** | 数据内核与实时协同 | 两个客户端同时编辑同一张表实时可见；越权用户读不到该隐藏的行与字段；审计可还原一次改动 | 身份、数据模型、记录与查询、协同、权限（基座）、视图（最小）、平台（审计/限额） |
| **M2** | 呈现与协作 | 一份数据多视图呈现且筛选互不干扰；评论与历史可追溯到人；Excel 可导入导出 | 视图（全类型）、协作（评论/历史）、数据进出、关联与查找引用、搜索、聚合、视图级权限 |
| **M3** | 数据进出与公式 | 匿名表单安全落库；公式改动自动重算；外部系统可订阅事件 | 表单收集、公式引擎、事件与出站、配额与运维、备份恢复 |
| **M4** | 流程与洞察 | 「新增记录 → 通知 → 汇总」全自动闭环 | 工作流、仪表盘、通知 |
| **M5** | 智能与组装 | 未配置 AI 时功能整体关闭且不影响其他能力；页面可组装成应用 | AI、页面、插件扩展点 |

```mermaid
gantt
    title 里程碑依赖
    dateFormat X
    axisFormat %s
    section 内核
    M1 数据内核与实时协同 :m1, 0, 1
    section 呈现
    M2 呈现与协作 :m2, after m1, 1
    section 数据
    M3 数据进出与公式 :m3, after m2, 1
    section 流程
    M4 流程与洞察 :m4, after m3, 1
    section 智能
    M5 智能与组装 :m5, after m4, 1
```

---

## 5. API 约定

完整端点与 Schema 见 **`docs/api/openapi.yaml`**（OpenAPI 3.0.3，YAML，多 `$ref` 复用）。本节只写所有端点共享的规则。

### 5.1 基本形态

- 基础路径 `/v1`，资源层级：`/v1/apps/{app_id}/tables/{table_id}/...`；文末提到的扁平别名（`/v1/tables/{table_id}`）为可选便捷路径，M2 评估。
- 所有资源 ID 全局唯一（ULID），因此扁平访问不产生歧义。
- 请求与响应 `application/json`；时间为 RFC3339 UTC；金额与小数用字符串传输以避免浮点误差。

### 5.2 认证

`Authorization: Bearer <access_token>`。`POST /v1/auth/login` 换取 access（15 分钟）与 refresh（7 天）。管理面使用同一套令牌，但要求 `platform_admin` 或 `tenant_admin` 作用域。

### 5.3 错误

统一响应体：`{"error":{"code":"...","message":"...","request_id":"...","details":{...}}}`。

| 类别 | 示例码 | HTTP |
|---|---|---|
| 认证 | `auth.invalid_credentials`、`auth.token_expired` | 401 |
| 授权 | `perm.denied`、`field.forbidden`、`scope.insufficient` | 403 |
| 不存在 | `resource.not_found` | 404 |
| 冲突 | `record.version_conflict`、`field.type_mismatch`、`table.name_conflict`、`group.name_conflict`、`tenant.name_conflict`、`user.username_conflict`、`role.bound`、`role.system`、`group.bound`、`idempotency.in_progress`、`idempotency.key_reused`、`records.table_busy` | 409 |
| 校验 | `validation.invalid`（附 `details.fields[]`）、`validation.limits_not_supported`、`validation.unsupported_resource_type` | 422 |
| 请求体 | `request.unsupported_media_type` | 415 |
| 限额（配额） | `limit.app_count_exceeded`、`limit.record_count_exceeded` | 409 |
| 限额（体积） | `limit.import_file_exceeded` | 413 |
| 限额（单次请求量） | `limit.import_rows_exceeded`、`limit.page_size_exceeded`、`limit.batch_size_exceeded`、`limit.option_count_exceeded`、`limit.convert_rows_exceeded`、`limit.restore_records_exceeded`、`limit.export_too_large`、`limit.mention_count_exceeded` | 422 |
| 限额（速率） | `limit.rate_exceeded` | 429 |
| 功能开关 | `feature.disabled`（F-PLT-003 的开关关闭时） | 501 |
| 任务终态 | `job.cancelled`、`job.failed`、`job.handler_unavailable` | 非 HTTP 码：任务行终态的 `job.error.code`（`GET /v1/jobs/{job_id}`） |
| 服务端 | `internal.error`、`internal.unavailable`、`records.write_timeout`（导入语句超时，可重试） | 500 / 503 |

限额类跨四档状态码，**不是只有 429/409**：配额（应用/记录数）409、导入文件体积 413、单次请求内上限
（导入行数、页大小、批量大小、选项数、恢复条数、导出体积）422、速率与并发连接 429。集成者的通用错误
处理必须把 413/422 一并归到限额分支，只按 429/409 判会把「缩小请求再试」的限额失败误判成参数校验失败。

上表本轮补齐了 15 个「代码里返回、全库却没有登记」的码（refactor-07 票 28）：`feature.disabled`、
`group.bound`、`group.name_conflict`、`role.bound`、`role.system`、`tenant.name_conflict`、
`user.username_conflict`、`idempotency.in_progress`、`idempotency.key_reused`、`job.cancelled`、
`job.failed`、`job.handler_unavailable`、`request.unsupported_media_type`、
`validation.limits_not_supported`、`validation.unsupported_resource_type`。其中 `job.*` 三个**不是 HTTP
错误码**：它们是任务行终态的 `error.code`（`GET /v1/jobs/{job_id}` 的 `job.error.code`），出现在 202 之后
的异步结果里；处理器返回的 typed 错误会原样成为 `error.code`（如 `limit.import_rows_exceeded`），
`context.Canceled` 归为 `job.cancelled`，其余归为 `job.failed`，进程内没有该类型的 handler 时为
`job.handler_unavailable`。

### 5.4 分页

分页形态**按资源声明**，不是所有列表都同时支持两种。规格在 `docs/api/openapi.yaml` 用
`x-pagination: offset|keyset|both|none` 标注每个 operation，`scripts/validate_openapi.py`
（`make spec`）校验标注与请求参数、响应字段是否一致：标 `offset` 必须声明
`limit`+`offset` 且响应含 `total`；标 `both` 三个参数齐全且响应含 `total` 与
`next_cursor`；标 `none` 不得声明 `offset`/`cursor`，也不得返回 `next_cursor`。

当前归属：

| `x-pagination` | 资源 | 请求 | 响应 |
|---|---|---|---|
| `offset` | apps、tables、fields、users、groups、tenants、roles、role-bindings、导入与导出任务列表（`tables/{id}/imports`、`tables/{id}/exports`）、notifications、comments、表级 history（`tables/{id}/history`） | `?offset=&limit=` | `items` + `total` |
| `both`（offset + cursor） | records 列表、records:query、视图取数 `views/{id}/records`、共享视图取数 `shared/views/{token}/records`、admin/audit、admin/alerts | `offset` 或 `cursor` 二选一 + `limit` | offset 页 `items`+`total`；cursor 页 `items`+`next_cursor` |
| `none` | 其余非列表端点（含 `records:aggregate`、`records:search`、记录级 history、任务详情 `jobs/{id}`、`imports/{id}`、`exports/{id}`、产物下载、`notifications:read`、`admin/audit/exports`、`admin/search:reindex`），以及不分页的小列表（如 `groups/{id}/members`、`tables/{id}/views`） | 无分页参数 | 无 `total`/`next_cursor` |

- `limit` 默认 100、上限 1000（协议上限）；租户配置只能下调上限，不能放宽。默认页大小随租户上限收敛（租户上限低于 100 时默认取该上限），只有请求显式传入的 `limit` 才判上限。
- 只有 `offset` 的资源收到 `?cursor=` 返回 422 `pagination.cursor_unsupported`：不静默按 offset
  返回第一页，否则客户端会把「第一页」当成「已到末页」。
- `both` 资源在同一请求里同时给 `offset` 与 `cursor` 仍返回 422 `validation.invalid`（没有优先级）。
- cursor 页不返回 `total`：翻页不回退成全表 count。需要总数的客户端用 offset 形态。
- 分组视图取数虽然标 `both`，但只接受 offset：带 `cursor` 返回 422 `pagination.cursor_unsupported`，
  分组页也不返回 `next_cursor`（键集游标不携带分组维度）。
- 搜索与聚合标 `none`：两者都不分页；搜索的 `limit` 默认 20、上限 100，命中超出时置 `truncated`。
- 游标由 HMAC-SHA256 签名（密钥来自 `CURSOR_SECRET`），篡改、跨表、跨排序一律 422。
- `keyset`（纯游标）目前没有资源，枚举值保留给后续新增的列表声明。

### 5.5 幂等与并发

- 写请求可带 `Idempotency-Key`，24 小时内相同键返回首次结果。
- 记录更新必须带 `version`（乐观锁）；版本不匹配返回 `409 record.version_conflict` 并附当前版本，**不覆盖、不静默丢弃**。
- 协同通道内的单元格写入用 `base_version` 表达「我基于哪个版本写的」，裁决口径与 §11 `F-COL-006` **同一句**：`base_version` 落后而字段不可合并时按后写胜（LWW）——写入生效、最终值等于后到者、`op_applied.overwritten=true` 并带 `previous_value`、被覆盖前值进审计，**不返回 `conflict`**、不静默丢弃；`conflict` 只在无法裁决时发出（`record_deleted`、`base_version_ahead`）。可合并的文本类型按 `F-COL-007` 走字符级合并。两条通道的差别只在「能否裁决」：REST 的 `version` 不匹配说明调用者拿的不是最新状态，协同的 `base_version` 落后说明同一字段被并发写了两次，后者有确定的胜者，所以不报冲突。

### 5.6 限流

按租户与用户双层令牌桶，超限 `429 limit.rate_exceeded` 并附 `Retry-After`。协同连接单独计数。

### 5.7 实时协同协议

协同走 WebSocket `GET /v1/collab?table_id=...`（升级请求带令牌），**不由 OpenAPI 描述**，消息格式见 §12 与 `docs/api/collab-protocol.md`（M1 交付）。

---

## 6. 非功能与平台约束

### 6.1 默认限额（可热更、按租户可覆盖；标「常量」的行是编译期固定值）

| 项 | 默认值 |
|---|---|
| 每租户应用数 | 200 |
| 每应用数据表数 | 50 |
| 每表字段数 | 200 |
| 每表记录数 | 1,000,000 |
| 单字段文本长度 | 100,000 字符 |
| 单选/多选选项数 | 2,000 |
| 单次批量写入 | 1,000 条 |
| 单页返回 | 1,000 条 |
| 每表视图数 | 50（`limit.view_count`；超限 409 `limit.view_count_exceeded`） |
| 单条评论提及主体数 | 50 个（`limit.mentions_per_comment`；群组按展开成员各计一个；超限 422 `limit.mention_count_exceeded`） |
| 单次导入文件 | 50 MiB（`limit.import_file_bytes`） |
| 单次导入数据行 | 100,000 行（`limit.import_rows`） |
| 单次类型转换数据行 | 100,000 行（`limit.convert_rows`；超限 422 `limit.convert_rows_exceeded`，提示改走异步任务） |
| 单次转换批大小 | 1,000 行（`limit.convert_batch`；按主键游标分批读写，内存上界是批大小而不是整表） |
| 单次表级恢复记录 | 10,000 条（常量 `records.RestoreRecordLimit`，不可热更、不可按租户覆盖） |
| 搜索返回 | 100 条（默认 20，不翻页） |
| 单租户请求速率 | 100 req/s（用户级 20 req/s） |
| 单租户协同连接 | 500 |
| 单条协同消息 | 64 KB |
| 任务 worker | 2 个（单租户并发 1） |
| 每记录评论数 | 1,000（常量，不可热更、不可按租户覆盖） |
| 审计保留 | 180 天 |
| 产物保留 | 7 天（过期下载 410） |
| 单请求超时 | 30 s |

表里标「常量」的两行是编译期固定值，不在 `configsvc` registry 里：单次表级恢复记录数由
`records.RestoreRecordLimit` 决定，每记录评论数由 `internal/comments` 包内上限决定——两者都不可热更、
也不可按租户覆盖，调它们要改代码。其余各行都有对应的 registry 键，可热更并按租户覆盖。

限额的租户覆盖只能**下调**全局值，三条口径（refactor-07 票 16，决策 D9）：

- **写期校验**：租户写入必须 ≤ 全局有效值，否则 422 `validation.invalid`，`details.global` 给出越界键的全局值；平台下调全局值本身不被阻塞，租户也不能借一次写把旧值写回。
- **读期取 min**：`GET /v1/admin/limits` 与执行路径的生效值一律按 `min(存储覆盖, 全局有效值)` 计算；**不改写**存储行，所以「平台已下调、租户覆盖更高」表现为存储值与生效值的差，而不是一次无声的重写。
- **下调不级联**：平台下调不回收既有租户覆盖；该租户的生效值立即降到新下限，它下一次写入原值会被 422 拒绝。

### 6.2 性能目标（p95，单实例基准）

| 场景 | 目标 |
|---|---|
| 记录列表（10 万行表，带筛选） | ≤ 200 ms |
| 单条写入（含协同广播） | ≤ 100 ms |
| 协同广播到对端可见 | ≤ 150 ms |
| 断线补齐 1 万条操作 | ≤ 1 s |
| 权限判定（缓存命中） | ≤ 5 ms |

### 6.3 审计与告警

审计对象：认证、权限变更、数据表/字段结构变更、记录写入与删除、导出、管理面配置变更。每条含操作者、租户、资源、动作、前后摘要、`request_id`、时间。

告警事件：不可回退错误、写失败、协同背压丢弃前告警、备份失败。告警事件落库并保留，供事后复盘（对应立项要求“告警事件存档”）。

### 6.4 日志

结构化 JSON；字段含 `ts`、`level`、`request_id`、`tenant_id`、`user_id`、`event`、`duration_ms`。**禁止**记录令牌、密码、字段明文值（值仅记哈希或长度）。

---

## 7. 未排期与明确不做

| 项 | 状态 | 说明 |
|---|---|---|
| 附件字段（文件上传/预览） | **未排期** | 依赖对象存储与配额体系；连带画册视图封面、图片类组件一并延后 |
| 画册视图 | 未排期 | 强依赖附件 |
| 地理位置字段 | 未排期 | |
| 流程字段（Stage）、按钮字段 | 未排期 | 与工作流 M4 一并评估 |
| 群组字段 | 未排期 | 群组作为权限主体已支持，字段形态延后 |
| 邮件 / IM 通知渠道 | 不做 | 只做站内 + 出站 Webhook |
| 商业化（套餐/计费/试用） | 不做 | 只保留技术限额 |
| 前端 / 管理后台 UI | 不做 | 本仓库只出 API |
| 插件运行时沙箱 | 未排期 | M5 只定扩展点，不实现装载执行 |

## 8. 能力域：身份与租户（ID）

### F-ID-001 创建租户
- 里程碑：M1
- 行为：平台管理员创建租户，同时生成该租户的初始管理员账号；租户状态、限额覆盖留空表示继承全局默认。
- 验收：Given 调用者无 `platform_admin`，When 调 `POST /v1/tenants`，Then 返回 403 `scope.insufficient`；Given 创建成功，Then 产生审计记录且租户管理员可登录。
- API：`POST /v1/tenants`｜数据：`tenants`、`users`｜权限：`platform_admin`｜错误：`validation.invalid`

### F-ID-002 租户信息与状态
- 里程碑：M1
- 行为：查询与更新租户名称、状态（active / suspended）、限额覆盖；suspended 后该租户所有请求返回 403 `tenant.suspended`。
- 验收：Given 租户被挂起，When 其成员调用任意 API，Then 返回 403 且不得写入数据。
- API：`GET|PATCH /v1/tenants/{tenant_id}`｜数据：`tenants`｜权限：`platform_admin` 或本租户 `tenant_admin`（仅限自身）

### F-ID-003 用户管理
- 里程碑：M1
- 行为：租户管理员创建用户（用户名、邮箱、初始密码）、禁用/启用、重置密码；不提供自助注册。
- 验收：Given 重复邮箱，When 创建用户，Then 409 `user.email_conflict`；Given 用户被禁用，When 登录，Then 401 `auth.account_disabled`。
- API：`POST|GET /v1/users`、`GET|PATCH /v1/users/{user_id}`、`POST /v1/users/{user_id}/password-reset`｜数据：`users`（含 `external_id`、`idp` 预留）｜权限：`tenant_admin`

### F-ID-004 用户组管理
- 里程碑：M1
- 行为：创建/改名/删除组；组是权限主体（Principal）的一种，用于批量授权。
- 验收：Given 组内成员 A，When 该组被授予某应用可读，Then A 获得可读而无需单独授权。
- API：`POST|GET /v1/groups`、`GET|PATCH|DELETE /v1/groups/{group_id}`｜数据：`groups`｜权限：`tenant_admin`

### F-ID-005 组成员
- 里程碑：M1
- 行为：批量增删组成员；成员变更立即使该主体相关权限缓存失效。
- 验收：Given 成员被移出组，When 其立即访问该组授权资源，Then 权限已收紧（缓存已失效）。
- API：`GET|POST|DELETE /v1/groups/{group_id}/members`｜数据：`group_members`｜权限：`tenant_admin`

### F-ID-006 本地登录
- 里程碑：M1
- 行为：用户名 + 密码换取 access/refresh 令牌；登录失败计数，连续失败触发短时锁定；令牌载荷含租户、用户、作用域。
- 验收：Given 密码错误 5 次，When 再次尝试，Then 429/423 并按策略锁定；Given 密码正确，Then 返回两枚令牌且过期时间符合约定。
- API：`POST /v1/auth/login`｜数据：`users`、`login_attempts`｜权限：匿名｜错误：`auth.invalid_credentials`、`auth.account_locked`

### F-ID-007 令牌刷新与注销
- 里程碑：M1
- 行为：refresh 令牌一次性轮换（旧令牌立即失效）；注销使 refresh 失效；access 过期由客户端刷新。
- 验收：Given 旧 refresh 已被使用，When 再次使用，Then 401 `auth.refresh_reused` 并吊销该链。
- API：`POST /v1/auth/refresh`、`POST /v1/auth/logout`｜数据：`refresh_tokens`｜权限：本人

### F-ID-008 OIDC 登录（预留）
- 里程碑：M5（接入 Keycloak 时启用）
- 行为：标准授权码流程：`/v1/auth/oidc/authorize` 跳转、`/v1/auth/oidc/callback` 换取本地令牌；按 `issuer + sub` 绑定用户（`external_id`、`idp`）。未配置 Provider 时返回 501。
- 验收：Given 未配置 OIDC，When 访问 authorize，Then 501 `auth.oidc_not_configured`；Given 已配置，When 首次登录，Then 自动建用户并归属正确租户。
- API：`GET /v1/auth/oidc/authorize`、`GET /v1/auth/oidc/callback`｜数据：`users`、`oidc_providers`｜权限：匿名

### F-ID-009 当前身份
- 里程碑：M1
- 行为：返回当前用户、所属租户、所在组、可访问应用与作用域，供前端决定入口。
- 验收：Given 登录用户，When 调 `/me`，Then 返回的作用域与后续接口实际判定一致。
- API：`GET /v1/auth/me`｜数据：`users`、`groups`、`role_bindings`｜权限：本人

---

## 9. 能力域：数据模型（MDL）

### F-MDL-001 创建应用
- 里程碑：M1
- 行为：在租户下创建应用（顶层容器），自动建立一张默认数据表与索引字段。
- 验收：Given 租户应用数已达上限，When 创建，Then 409 `limit.app_count_exceeded`；Given 创建成功，Then 默认表与字段可立即写入。
- API：`POST /v1/apps`｜数据：`apps`、`tables`、`fields`｜权限：租户成员（可配置谁能建）｜错误：`limit.app_count_exceeded`、`validation.invalid`

### F-MDL-002 应用查询与生命周期
- 里程碑：M1
- 行为：列表（按可见性过滤）、详情、改名/描述、软删除（30 天内可恢复，之后清理）。
- 验收：Given 无权限用户，When 列出应用，Then 结果中不出现该应用（不报错也不泄露存在性）。
- API：`GET /v1/apps`、`GET|PATCH|DELETE /v1/apps/{app_id}`、`POST /v1/apps/{app_id}/restore`｜数据：`apps`｜权限：`app:read` / `app:manage`

### F-MDL-003 创建数据表
- 里程碑：M1
- 行为：在应用内建表，指定名称与初始字段；建表即初始化表级 `seq` 与索引。
- 验收：Given 同名表，When 创建，Then 409 `table.name_conflict`；Given 应用表数达上限，Then 409 `limit.table_count_exceeded`。
- API：`POST /v1/apps/{app_id}/tables`｜数据：`tables`｜权限：`table:manage`

### F-MDL-004 数据表查询与生命周期
- 里程碑：M1
- 行为：列表、详情、改名、软删除；删除表时其记录进入归档而非物理丢弃。
- 验收：Given 表被删除，When 查询列表，Then 默认不出现；Given 恢复，Then 记录与字段定义完整回来。
- API：`GET /v1/apps/{app_id}/tables`、`GET|PATCH|DELETE /v1/tables/{table_id}`｜数据：`tables`、`records`｜权限：`table:read` / `table:manage`

### F-MDL-005 创建字段（M1 类型集）
- 里程碑：M1
- 行为：支持 文本、数字、单选、多选、日期、复选框、人员、电话、超链接、自动编号、创建时间、创建人、更新时间、更新人；字段属性（精度、日期格式、选项、是否多选）随类型校验。
- 验收：Given 非法属性（如数字字段给日期格式），When 创建，Then 422 并指出字段；Given 字段数达上限，Then 409 `limit.field_count_exceeded`。
- API：`POST /v1/tables/{table_id}/fields`｜数据：`fields`｜权限：`table:manage`｜错误：`validation.invalid`

### F-MDL-006 更新字段
- 里程碑：M1
- 行为：改名称、描述、属性；类型变更仅允许白名单转换（如 文本→单选 需显式枚举选项），并执行全量值校验，失败则整体回滚。
- 验收：Given 表内存在无法转换的值，When 改类型，Then 409 `field.type_mismatch` 并给出首批冲突记录 ID；Given 成功，Then 已有记录值按新类型可读。
- API：`PATCH /v1/tables/{table_id}/fields/{field_id}`｜数据：`fields`、`records`｜权限：`table:manage`

### F-MDL-007 删除字段
- 里程碑：M1
- 行为：删除字段前把该字段全部取值写入 `deleted_field_values` 归档表（保留 30 天），随后从记录中移除键。
- 验收：Given 删除字段，When 30 天内申请恢复，Then 数据完整还原；Given 超期，Then 归档清理且不再可恢复。
- API：`DELETE /v1/tables/{table_id}/fields/{field_id}`｜数据：`fields`、`deleted_field_values`｜权限：`table:manage`｜约束：索引列不可删

### F-MDL-008 字段顺序与索引列
- 里程碑：M1
- 行为：拖拽调整字段顺序；首列为索引列（不可删除/移动），其类型受限（文本、数字、日期、电话、超链接、公式）。
- 验收：Given 尝试删除索引列，Then 409 `field.index_locked`；Given 调整顺序，Then 所有视图的列序跟随（视图可覆盖显隐）。
- API：`POST /v1/tables/{table_id}/fields/reorder`｜数据：`fields.position`｜权限：`table:manage`

### F-MDL-009 单向关联字段
- 里程碑：M1（末）
- 行为：字段值引用另一张表的记录 ID；读取时返回被引用记录的索引列摘要，不复制数据。
- 验收：Given 被引用记录被删除，Then 字段值降级为空并在响应中标记 `dangling`，不级联删除引用方。
- API：`POST /v1/tables/{table_id}/fields`（`type=link`）｜数据：`fields`、`records`｜权限：`table:manage`

### F-MDL-010 双向关联与查找引用
- 里程碑：M2
- 行为：双向关联以 `record_links` 为唯一事实源，两侧字段互为镜像（写一侧即派生另一侧，删除正向字段联动删除反向字段）；`records.data` 里的关联值是派生快照，每日修复任务保证与边表一致。`lookup` 经本表一个关联字段单跳读对端字段值，只读、不落库，不做 rollup/二次展开。
- 验收：Given A 表关联 B 表，When 在 B 侧写入关联，Then A 侧立即可见，且边表与两侧镜像在同一事务内写完；Given `lookup` 引用另一个 `lookup` 或指向对端表的 `lookup` 字段（需要第二跳），Then 422 `validation.link_depth_exceeded`；Given 删除正向关联字段，Then 反向字段联动删除；Given 写 `lookup` 单元格，Then 422 `field.readonly`。
- API：`POST /v1/tables/{table_id}/fields`（`type=duplex_link` / `lookup`）｜数据：`fields`、`record_links`（`records.data` 为派生快照）｜权限：`table:manage`

### F-MDL-011 公式字段
- 里程碑：M3
- 行为：表达式引用本表字段，支持算术、文本、日期、逻辑与聚合函数；依赖变更触发增量重算；循环引用报错。
- 验收：Given 公式引用自身，Then 409 `formula.cycle_detected`；Given 被引用字段值变化，Then 该记录公式值在下一次写入返回前已更新。
- API：`POST /v1/tables/{table_id}/fields`（`type=formula`）、`POST /v1/tables/{table_id}/fields/{field_id}/validate`｜数据：`fields`、`formula_cache`｜权限：`table:manage`

### F-MDL-012 系统字段与自动编号
- 里程碑：M1
- 行为：系统自动维护创建/更新时间与操作者；自动编号按表单调递增，删除记录不回收编号。
- 验收：Given 客户端试图写系统字段，Then 422 `field.readonly`；Given 并发创建记录，Then 编号不重复不跳号（允许回滚造成空洞则须在文档注明）。
- API：随记录写入隐式生效｜数据：`records`、`tables.autonumber_seq`｜权限：系统

---

## 10. 能力域：记录与查询（REC）

### F-REC-001 创建记录
- 里程碑：M1
- 行为：按字段定义校验后写入 `data`，同时递增表级 `seq` 并产生协同操作；返回记录含 `version`。
- 验收：Given 缺必填字段，Then 422 且逐字段说明；Given 并发创建，Then 两条记录都成功且 `seq` 严格递增。
- API：`POST /v1/tables/{table_id}/records`｜数据：`records`、`operations`｜权限：`record:create`｜幂等：支持 `Idempotency-Key`

### F-REC-002 读取记录
- 里程碑：M1
- 行为：按 ID 取单条；按字段级权限裁剪输出（无权限字段整体省略，不返回 null）；同时下发**可写性**：`can_write`（持有 `record:update` 且该行当前值命中行谓词）与 `fields_writable`（可写字段 ID，升序，已排除服务端维护字段），两者总是存在（ADR-0017）。
- 验收：Given 用户对字段 F 无权限，Then 响应中无 F 键且元数据标记 `fields_omitted`；Given 显式 `fields=F`，Then 403 `field.forbidden`；Given 用户只有 `record:read`，Then `can_write=false` 且 `fields_writable=[]`；Given 字段不可写，Then 该字段不在 `fields_writable` 中且写入返回 403 `field.forbidden`。
- API：`GET /v1/tables/{table_id}/records/{record_id}`｜数据：`records`｜权限：`record:read`｜错误：`field.forbidden`

### F-REC-003 更新记录
- 里程碑：M1
- 行为：必须携带 `version`；只更新提交的字段，未提交字段不动；版本不匹配返回冲突并附当前值摘要。
- 验收：Given 两客户端基于同一版本提交，Then 先到者成功、后到者 409 且可见最新版本；Given 值为 null，Then 明确清除该字段（与“不提交”区分）。
- API：`PATCH /v1/tables/{table_id}/records/{record_id}`｜数据：`records`、`operations`｜权限：`record:update`

### F-REC-004 删除记录
- 里程碑：M1
- 行为：软删除（`deleted_at`），30 天内可恢复；协同通道广播删除事件；关联引用降级为 dangling。
- 验收：Given 删除后查询，Then 默认不出现；Given 恢复，Then 原 `data` 与 `version` 连续（不丢失中间修改）。
- API：`DELETE /v1/tables/{table_id}/records/{record_id}`、`POST .../records/{record_id}/restore`｜数据：`records`｜权限：`record:delete`

### F-REC-005 批量写入
- 里程碑：M1
- 行为：单次最多 1,000 条，**全成功或全失败**；每条独立版本校验；返回逐条结果索引。
- 验收：Given 第 3 条校验失败，Then 整批回滚且指出第 3 条原因；Given 超 1,000 条，Then 422 `limit.batch_size_exceeded`。
- API：`POST /v1/tables/{table_id}/records:batchCreate`、`:batchUpdate`、`:batchDelete`｜数据：`records`、`operations`｜权限：对应写权限

### F-REC-006 列表查询与筛选 DSL
- 里程碑：M1
- 行为：JSON DSL 表达条件（`and/or/not` 嵌套，叶子为 `field/op/value`），算子按字段类型开放（文本 `eq/contains/starts_with`、数字 `gt/gte/lt/lte/between`、日期区间、人员 `has_member`、选项 `has_any/has_all`）；服务端编译为 SQL，禁止客户端传原始 SQL。
- 验收：Given 条件嵌套 3 层，Then 结果正确且 p95 ≤ 200 ms（10 万行）；Given 字段类型不支持该算子，Then 422 `validation.operator_not_supported`。
- API：`POST /v1/tables/{table_id}/records:query`｜数据：`records`｜权限：`record:read`（自动叠加行级谓词）；响应中的每条记录同 F-REC-002 带 `can_write` / `fields_writable`

### F-REC-007 排序与分页
- 里程碑：M1
- 行为：多键排序（最多 3 键），同时支持 offset 与 cursor（records 属 `x-pagination: both`，其他资源的形态见 §5.4）；两者互斥；跨页期间数据变更由客户端按 `version` 处理。
- 验收：Given 传 offset 与 cursor，Then 422；Given 10 万行按非索引字段排序，Then 响应在目标 p95 内（否则要求建表达式索引）。
- API：同 F-REC-006（`sort`、`offset`/`cursor`、`limit`）｜数据：`records`｜权限：`record:read`

### F-REC-008 聚合统计
- 里程碑：M2
- 行为：`count/sum/avg/min/max` + `group_by`（最多 2 个维度）返回桶与指标；`count` 允许任意存储字段，其余指标只允许数字字段；分组维度白名单为文本、单选、多选、日期、复选框、人员、关联，`lookup`/公式字段与数字字段作维度一律 422 `validation.aggregate_not_supported`；桶上限 1,000（超出返回前 1,000 个桶并置 `truncated`，同时记 warning，不静默截断）；指标值按精确 numeric 计算后以规范十进制数字返回；受行级权限与字段可读性约束，`x-pagination: none`。
- 验收：Given 用户仅可见部分行，Then 聚合只统计其可见行；Given 分组维度超过 2 个或类型不可枚举，Then 422 `validation.aggregate_not_supported`；Given 桶数超过 1,000，Then 返回前 1,000 个并置 `truncated: true`。
- API：`POST /v1/tables/{table_id}/records:aggregate`（`x-pagination: none`）｜数据：`records`｜权限：`record:read`

### F-REC-009 全表搜索
- 里程碑：M2
- 行为：对调用者可读的文本类字段（`text`/`phone`/`url`）做分词搜索并返回高亮片段：分词器是 gse（进程启动构建一次，可用业务词典），索引是 `record_search` 上的 `to_tsvector('simple', tokens)` 表达式 GIN，查询用 `plainto_tsquery('simple')` 做全词 AND 匹配；索引在写事务内维护（创建、更新、单元格写入、软删、恢复、字段删除与恢复同步），失败整体回滚。命中按记录 ID 升序、不按相关度打分，`limit` 默认 20、上限 100，`x-pagination: none`（`truncated` 表示命中超出 `limit`）。索引的词空间由配置键 `search.model` 记录，与运行模型不一致时返回 409 `search.reindex_required`；`POST /v1/admin/search:reindex` 触发按租户全量重建（202 + Job），启动自检为不一致的活跃租户入队。
- 验收：Given 搜索词命中 3 条，Then 返回 3 条与高亮片段，不可读字段既不参与匹配也不出现在返回里；Given 命中数超过 `limit`，Then 置 `truncated: true` 且不提供翻页；Given `search.model` 与运行模型不一致，Then 409 `search.reindex_required` 而不返回半成品结果；Given 触发 reindex，Then 任务进度可查，完成后 `search.model` 写回并恢复可搜。
- API：`GET /v1/tables/{table_id}/records:search?q=&fields=&limit=`、`POST /v1/admin/search:reindex`｜数据：`records`、`record_search`、`configs`（`search.model`）｜权限：`record:read` / `platform_admin`

### F-REC-010 字段级校验规则
- 里程碑：M1
- 行为：必填、唯一（可选）、长度、数值区间、选项合法性、日期格式；校验在执行前完成，失败整条拒绝。
- 验收：Given 唯一字段重复值，Then 409 `validation.duplicate_value` 并指出字段；Given 批量中某条重复，Then 整批回滚。
- API：随写入生效；`POST /v1/tables/{table_id}/records:validate` 提供干跑｜数据：`fields`、`records`｜权限：写权限

---

## 11. 能力域：实时协同（COL）

### F-COL-001 建立协同连接
- 里程碑：M1
- 行为：`GET /v1/collab?table_id=...` 升级为 WebSocket；握手校验令牌与表级读权限；成功后下发当前 `seq` 与订阅确认。
- 验收：Given 无表读权限，Then 握手阶段 403 并关闭；Given 连接成功，Then 收到 `hello{seq}` 后才允许发送操作。
- API：WebSocket `/v1/collab`｜数据：`collab_sessions`（内存态）｜权限：`record:read`

### F-COL-002 提交单元格操作
- 里程碑：M1
- 行为：客户端发送 `op{record_id, field_id, base_version, value}`；服务端校验权限与版本后执行，成功则分配全局 `seq` 并广播。
- 验收：Given `base_version` 落后且非可合并类型，Then 按 F-COL-006 的后写胜裁决：写入生效、最终值等于后到者、被覆盖值写入审计，**不返回 `conflict`**、不静默丢弃；Given `base_version` 超前或记录已删除，Then 返回 `conflict` 且 `reason` 为 `base_version_ahead` / `record_deleted`，不覆盖；Given 无字段写权限，Then `forbidden`，连接不断开。
- API：WebSocket 消息 `op`｜数据：`records`、`operations`、`audit_logs`｜权限：`record:update` + 字段权限
- 裁决（refactor-07，2026-12-01）：本条原先的「`base_version` 落后 → 返回 `conflict` 并附当前值、不覆盖」验收与 F-COL-006 的最后写入者胜互相矛盾，**被 F-COL-006 取代**——实现、`docs/api/collab-protocol.md` 与 F-COL-007 的合并路径都只做后写胜。降级说明：服务端不再把「落后一个版本」当成可拒绝的冲突，客户端收不到带当前值的 `conflict`，必须以 `op_applied` 的服务端值为准，并从 `op_applied.previous_value`（`overwritten=true`）与 `record.update` 审计里的被覆盖前值生成覆盖提示；`conflict` 帧只保留 `record_deleted` 与 `base_version_ahead` 两种「无法裁决」的理由。可合并的文本类型不适用本条，按 F-COL-007 走字符级合并。

### F-COL-003 操作广播与序号
- 里程碑：M1
- 行为：每个成功操作按表级 `seq` 单调递增广播给同表订阅者（含发起者，用于确认）；广播包含操作者、字段、结果值摘要。
- 验收：Given 同一表两个客户端，Then 双方观察到的 `seq` 序列一致且无空洞；Given 广播失败，Then 该操作标记 `unbroadcast` 并由补齐机制兜底。
- API：WebSocket 消息 `op_applied`｜数据：`operations`｜权限：同表订阅者

### F-COL-004 断线补齐
- 里程碑：M1
- 行为：客户端带 `since=seq` 重连，服务端返回该 `seq` 之后的增量操作；增量过多时改发快照 + 新 `seq`。
- 验收：Given 断线 1 万条操作，Then 补齐 ≤ 1 s；Given 增量超出窗口，Then 明确返回 `snapshot_required` 而非静默丢操作。
- API：WebSocket `resume{since}` → `ops[]` 或 `snapshot`｜数据：`operations`（保留窗口可配）｜权限：同表订阅者

### F-COL-005 在线状态与光标
- 里程碑：M1
- 行为：广播在线成员、正在编辑的单元格、光标位置；瞬时消息不落库、不进入审计。
- 验收：Given 用户关闭页面，Then 其在线状态在心跳超时后消失；Given 高频移动光标，Then 服务端按节流合并而非逐条转发。
- API：WebSocket `presence` / `cursor`｜数据：无｜权限：同表订阅者

### F-COL-006 冲突裁决与审计
- 里程碑：M1
- 行为：不可合并类型采用最后写入者胜（按服务端接收序），被覆盖值写入审计（广播帧 `op_applied.overwritten=true` 并带 `previous_value`，审计为 `record.update` 的前值）；可合并类型进入合并流程。`conflict` 只在无法裁决时发出（`record_deleted` / `base_version_ahead`）；`base_version` 落后属于可裁决，按本条覆盖、不发 `conflict`。
- 验收：Given 两次写入冲突，Then 最终值等于后到者，且审计中可查到被覆盖的前值；Given `base_version` 落后且字段不可合并，Then 后写者胜、`op_applied.overwritten=true` 并带前值、不返回 `conflict`（F-COL-002 原先「落后即 `conflict`」的验收已被本条取代）；Given 同一操作重复投递，Then 按幂等键只生效一次。
- API：WebSocket `op` → `op_applied` / `conflict`｜数据：`operations`、`audit_logs`｜权限：系统

### F-COL-007 文本合并
- 里程碑：M1 段落级 → M2 字符级
- 行为：文本字段不再整体覆盖，改为字符级 CRDT 合并：一个 `(record, field)` 一个 ygo 文档（Yjs V1/V2 线格式兼容），并发插入/删除任意位置都收敛，不静默丢输入；客户端断线后带 `state_vector` 发 `text_state` 只补增量，落后过多或服务端重建时回 `text_snapshot`（语义是替换本地文档）。字符事实源是 `text_crdt`（压缩快照 + 状态向量 + `through_seq`）与 `text_crdt_updates`（快照后的增量，200 条或 512 KiB 触发压缩），`records.data` 的文本是渲染快照：渲染结果仍以普通 `cell_write` 写回，字段权限、行谓词、校验、版本与表序号照旧；`merge3` 只保留给只带 `value` 的旧客户端与降级兜底。
- 验收：Given 两人同时在不同位置输入，Then 两端收敛且不丢字；Given 同一字符位同时输入，Then 收敛为确定结果且不静默丢失输入；Given 客户端带 `state_vector` 重连，Then 只收到该向量之后的增量（`update` 为空表示已最新）；Given 文档无法重建（缺基线、状态损坏或与 `records.data` 分歧），Then 以 `records.data` 为基线重建并给出 `degraded_reason` 与告警，文本不丢。
- API：WebSocket `op{text_update}`、`text_state` → `text_update` / `text_snapshot`｜数据：`records.data`（派生）、`text_crdt`、`text_crdt_updates`｜权限：字段读写权限（只能写不能读的调用方拒绝，避免回传全文）

### F-COL-008 背压与连接限额
- 里程碑：M1
- 行为：单租户连接数、单连接发送速率、待发队列均设阈值；超限先降级（丢弃 presence）再拒绝（断开写操作）。
- 验收：Given 待发队列超阈值，Then 丢弃可丢失消息并计数告警；Given 连接数超限，Then 新连接 429 并附 `Retry-After`。
- API：WebSocket 连接层｜数据：指标｜权限：系统

---

## 12. 能力域：视图（VEW）

### F-VEW-001 创建视图
- 里程碑：M1（表格视图）、M2（看板/日历/甘特/表单）
- 行为：为数据表创建视图，类型为 `grid`/`kanban`/`calendar`/`gantt`/`form` 五种之一，逐类型校验配置——`grid` 无额外要求（`group` 仍可配，≤2 个可枚举字段）；`kanban` 的 `config.group` 恰 1 个单选/多选字段；`calendar` 的 `config.date_field` 必填且为日期字段；`gantt` 的 `config.start_field` 与 `config.end_field` 必填、均为日期字段且不同（起止顺序由前端处理）；`form` 的 `config.form` 必填（字段属于本表、必填规则成立、提交限制合法）。类型只决定配置校验与前端渲染，不新增取数端点；类型创建后不可修改（切换需复制或新建）。画册视图因依赖附件标记未排期。
- 验收：Given 视图类型不在五种之内，Then 422 `validation.view_type_unsupported`（`details.supported` 列出五种）；Given 类型专属小节缺失或字段类型不符（如 `kanban` 无 `group`、`calendar` 的 `date_field` 不是日期），Then 422 `validation.invalid` 且 `details.fields[0].field` 指向该小节；Given 非 `form` 类型携带 `config.form`，Then 422 `validation.invalid`；Given 达上限，Then 409 `limit.view_count_exceeded`。
- API：`POST /v1/tables/{table_id}/views`｜数据：`views`｜权限：`view:manage`

### F-VEW-002 视图查询与生命周期
- 里程碑：M1
- 行为：列表、详情、改名、复制、删除；个人视图仅创建者可见，公共视图共享。
- 验收：Given 个人视图，Then 其他成员列表中不可见；Given 删除最后一个视图，Then 409（表至少保留一个视图）。
- API：`GET /v1/tables/{table_id}/views`、`GET|PATCH|DELETE /v1/views/{view_id}`、`POST /v1/views/{view_id}/duplicate`｜数据：`views`｜权限：`view:read` / `view:manage`

### F-VEW-003 筛选、排序与分组配置
- 里程碑：M1（筛选/排序）、M2（分组）
- 行为：视图保存自己的筛选 DSL、排序键与分组键；与记录查询共用同一 DSL 编译器与校验器；分组是最多 2 个可枚举字段（与聚合 `group_by` 同一白名单，保存时即校验，不留下「存得下、读不出」的配置）；配置变更立即生效。分组不是 M2 的拒绝项，取数侧按分组键优先排序并额外返回分组摘要。
- 验收：Given 两视图不同筛选，Then 取数互不影响；Given 分组字段被删除，Then 视图降级为无分组并提示修复；Given 分组超过 2 个字段或字段类型不可枚举，Then 422 `validation.invalid`（`details.fields[0].field=config.group`）；Given 分组视图取数带 `cursor`，Then 422 `pagination.cursor_unsupported`。
- API：`PATCH /v1/views/{view_id}`（`filter/sort/group`）｜数据：`views.config`｜权限：`view:manage`

### F-VEW-004 字段显隐与展示配置
- 里程碑：M1
- 行为：每视图独立控制字段显隐、顺序、列宽、行高；隐藏字段不参与返回（与权限裁剪可叠加）。
- 验收：Given 字段被视图隐藏，Then 取数响应不含该字段；Given 字段被权限裁剪，Then 即使视图显示也仍不返回。
- API：`PATCH /v1/views/{view_id}`（`fields[]`）｜数据：`views.config`｜权限：`view:manage`

### F-VEW-005 视图取数
- 里程碑：M1
- 行为：按视图配置（筛选 + 排序 + 分组 + 字段）返回数据，自动叠加行级谓词与字段裁剪；分组视图额外返回 `groups[]` 摘要（一维 `{field_id, value, count}`，二维再带 `key` 标识叶子分组）与 `groups_truncated`：摘要由与聚合同一次编译产出（同一筛选、同一行谓词、同一桶上限 1,000），`items` 的顺序是分组键优先、再视图排序、最后记录 ID 收尾，因此两者分组键首次出现顺序严格一致。分组视图**只支持 offset**，带 `cursor` 返回 422 `pagination.cursor_unsupported` 且分组页不返回 `next_cursor`；非分组视图支持 offset 与 cursor。
- 验收：Given 视图筛选与权限谓词同时存在，Then 二者取交集且不可绕过；Given 视图引用已删除字段，Then 自动忽略并在响应 `warnings` 中说明；Given 分组视图取数，Then `groups` 与 `items` 的分组顺序一致，超过 1,000 个分组时 `groups_truncated: true` 而 `items` 不受影响；Given 分组视图带 `cursor`，Then 422 `pagination.cursor_unsupported`；Given 分组字段对调用者不可读，Then 403 `field.forbidden`。
- API：`GET /v1/views/{view_id}/records`｜数据：`views`、`records`｜权限：`view:read` + `record:read`

### F-VEW-006 视图可见性与共享
- 里程碑：M2
- 行为：视图可见性为 `public`/`personal`/`restricted`（创建时只接受前两种，`restricted` 由共享端点设置且必须至少一个主体），`restricted` 的主体白名单（user/group）落 `view_subjects`，主体必须属于本租户（不存在与跨租户同一答案，不泄露存在性）；共享令牌只存 SHA-256（明文只在 201 响应出现一次），落 `view_share_tokens`，缺省 30 天过期、可撤销、撤销即失效。共享链接**需登录**，令牌只解锁视图的可见性与配置，不放宽记录与字段权限。共享变更写审计 `view.share.update` 并广播 `authz.changed`，不递增 `views.version`。
- 验收：Given 视图设为仅指定组可见，Then 其他成员 403 `view.forbidden` 且列表中不可见；Given 匿名访问 `/v1/shared/views/{token}/records`，Then 401；Given 令牌被撤销、过期或跨租户，Then 403 `view.share_token_invalid`；Given 令牌有效但调用者无 `record:read` 或命中行谓词之外，Then 仍按记录权限拒绝，令牌不放宽。
- API：`GET|PATCH /v1/views/{view_id}/sharing`、`POST /v1/views/{view_id}/sharing/tokens`、`DELETE /v1/views/{view_id}/sharing/tokens/{token_id}`、`GET /v1/shared/views/{token}/records`｜数据：`views.visibility`、`view_subjects`、`view_share_tokens`｜权限：`view:manage`（共享管理）/ `view:read` + `record:read`（令牌取数）

### F-VEW-007 视图配置协同
- 里程碑：M2
- 行为：视图配置走**独立版本空间**：`PATCH /v1/views/{view_id}`、`PATCH /v1/views/{view_id}/form`、`DELETE /v1/views/{view_id}` 提交后广播 `view_op{view_id, table_id, version, config, actor_id, at}` 或 `view_deleted{view_id, table_id, version, actor_id, at}`；载荷是**整份**配置（含表单、分组、字段列表），不是增量。版本由 `views.version` 唯一裁决：PATCH 的 `version` 不匹配返回 409 `view.version_conflict` 且不广播，不存在静默覆盖。视图事件**不占表 `seq`**：不写 `operations`、不推进表序号、不进入记录 `resume` 游标；只投递给提交时可见性快照内对该视图有 `view:read` 的订阅者。补齐语义是**快照一致**：服务端不重放视图事件，客户端重连后拉 `GET /v1/views/{view_id}` 覆盖本地；视图帧可丢弃，丢弃不影响记录实时性。配置消费侧显式处理跨通道引用并降级：引用已删字段 → 该小节忽略并在 `warnings` 说明；引用已删主体 → `restricted` 退化为**创建者与存活主体仍可见、其余不可见**（删除 A 组不连带撤销 B 组），同样写 `warnings`。降级说明随视图本身返回：`GET|PATCH /v1/views/{view_id}` 的响应带 `warnings[]`（无降级时不出现），与按视图取数同源。
- 验收：Given 两人同时改同一视图，Then 后到者 409 `view.version_conflict` 且不广播、配置不被静默覆盖；Given 视图的白名单主体被删除，Then 视图对创建者与存活主体仍可见、对其他人不可见（不退化成 public），`GET /v1/views/{view_id}` 的 `warnings` 指出被删主体；Given 视图引用已删字段，Then `GET|PATCH /v1/views/{view_id}` 与按视图取数返回同一批 `warnings`；Given 断线后重连，Then 以拉取视图详情为准（快照一致），记录 `seq` 不因视图事件推进；Given 订阅者失去该视图可见性，Then 收不到视图帧；Given 成功更新，Then 审计 `view.update` 记录前后配置差异。
- API：WebSocket `view_op` / `view_deleted`｜数据：`views`（`version`、`config`）｜权限：`view:manage`（写入）/ `view:read`（投递）

### F-VEW-008 表单视图配置
- 里程碑：M2
- 行为：表单视图定义字段顺序、必填、说明与提交限制（`once_per_identity`、`total`、`opens_at`/`closes_at`）；表单是视图的一种，`form_id` 即 `view_id`，配置落 `views.config.form`。M2 **只做配置读写**：`GET|PATCH /v1/views/{view_id}/form`，PATCH 是整段替换、`version` 可选；没有 `config.form` 的视图返回 200 与默认限制，不返回 404。公开表单的读取与提交端点（`GET /v1/public/forms/{form_id}`、`POST /v1/public/forms/{form_id}/submissions`）属 M3（F-IOF-004/005），M2 不挂载、返回 404。
- 验收：Given 非 `form` 类型视图携带 `config.form`，Then 422 `validation.invalid`（`details.fields[0].field=config.form`）；Given 字段被删除或类型不再可必填，Then 配置降级并写 `warnings`（`view.field_deleted` / `view.config_degraded`），保存时校验失败并指出；Given M2 访问公开表单端点，Then 404（限填一次等提交期语义由 M3 的提交端点执行，`409 form.already_submitted` 属 M3）。
- API：`GET|PATCH /v1/views/{view_id}/form`｜数据：`views.config.form`｜权限：`view:read` / `view:manage`

---

## 13. 能力域：权限（PRM）

### F-PRM-001 角色定义
- 里程碑：M1
- 行为：区分系统角色（所有者、管理员、编辑者、阅读者）与自定义角色；自定义角色声明资源类型 × 动作集合。
- 验收：Given 角色名重复，Then 409 `role.name_conflict`；Given 删除仍被绑定的角色，Then 409 要求先解绑。
- API：`POST|GET /v1/apps/{app_id}/roles`、`GET|PATCH|DELETE /v1/apps/{app_id}/roles/{role_id}`｜数据：`roles`｜权限：`role:manage`

### F-PRM-002 角色绑定
- 里程碑：M1
- 行为：把「主体 × 角色 × 资源」写入绑定表；主体可为用户或组；支持资源继承（应用 → 数据表 → 视图）。
- 验收：Given 同一主体在同一资源重复绑定，Then 幂等；Given 解绑，Then 相关权限缓存立即失效。
- API：`POST|GET|DELETE /v1/apps/{app_id}/role-bindings`｜数据：`role_bindings`｜权限：`role:manage`

### F-PRM-003 数据表级权限
- 里程碑：M1
- 行为：表级动作 `read / create / update / delete / manage`；可管理隐含全部，只读隐含读。
- 验收：Given 用户对表只有 read，When 写入，Then 403 `perm.denied`；Given 用户是资源所有者，Then 拥有全部动作。
- API：随各写接口生效｜数据：`role_bindings`｜权限：系统

### F-PRM-004 行级谓词权限
- 里程碑：M1
- 行为：角色可附带记录谓词（与筛选 DSL 同构），查询与聚合强制注入；写入时校验目标行是否落在可写范围。
- 验收：Given 谓词为“创建人 = 本人”，Then 列表只返回本人记录且无法通过改参数绕过；Given 写入他人记录，Then 403 `perm.row_forbidden`。
- API：`PATCH /v1/apps/{app_id}/roles/{role_id}`（`row_predicate`）｜数据：`roles`、`records`｜权限：`role:manage`

### F-PRM-005 字段级权限与裁剪
- 里程碑：M1
- 行为：逐字段声明 `read / write`；读时裁剪（省略键），写时拒绝并要求整条拒绝。
- 验收：Given 字段不可读，Then 响应无该键（不返回 null）；Given 批量写入含不可写字段，Then 整批拒绝并指出字段。
- API：`PATCH /v1/apps/{app_id}/roles/{role_id}`（`field_perms`）｜数据：`roles`｜权限：`role:manage`｜错误：`field.forbidden`

### F-PRM-006 视图级权限
- 里程碑：M2
- 行为：视图动作 `view:read`/`view:manage` 按**应用 → 数据表 → 视图**三级绑定继承（`manage` 蕴含 `read`）；视图绑定的资源是 `{type: view, id: view_id, table_id}`，只覆盖它指名的那一个视图，创建与列表没有具体视图（资源不带视图 ID），因此视图绑定不能授予「建视图」。视图绑定只能声明 `view` 家族，携带行谓词或字段权限是 422 `validation.permission_scope`。判定顺序固定为**可见性 → 视图动作 → 记录与字段权限**：个人视图对非创建者 404、`restricted` 视图对非白名单主体 403 `view.forbidden`、随后才判 `view:read`/`view:manage`，最后 `GET /views/{id}/records` 仍要求 `record:read` 并施加行谓词与字段裁剪。共享令牌只解锁视图的可见性与配置，不放宽记录权限。
- 验收：Given 视图对角色隐藏，Then 列表不含且直连 403 `view.forbidden`；Given 视图可读不可改，Then PATCH 403 而 GET 正常；Given 视图绑定携带行谓词或字段权限，Then 422 `validation.permission_scope`；Given 撤销视图绑定，Then 下一个请求即 403 `perm.denied`（同一实例无缓存窗口；跨实例经 `authz.changed` 通知失效，漏通知时兜底 ≤5 秒，即 `policy.DefaultCacheTTL`，见 ADR-0003）；Given 持有共享令牌但无 `record:read`，Then 403 `perm.denied`。
- API：随视图接口生效（`POST /v1/apps/{app_id}/role-bindings` 的 `resource_type=view`）｜数据：`views.visibility`、`view_subjects`、`role_bindings`｜权限：系统

### F-PRM-007 管理面作用域
- 里程碑：M1
- 行为：`platform_admin`（跨租户运维）与 `tenant_admin`（本租户管理）两级；管理面接口不接受应用级角色替代。
- 验收：Given tenant_admin 调平台接口，Then 403 `scope.insufficient`；Given platform_admin 调应用数据接口，Then 仍受应用权限约束（越权不可绕过）。
- API：`/v1/admin/**`｜数据：`users.scopes`｜权限：系统

### F-PRM-008 权限判定与缓存
- 里程碑：M1
- 行为：权限判定集中在策略层，输入（主体、资源、动作、行）→ 结果；绑定/角色/组成员变更触发定向缓存失效。
- 验收：Given 刚撤销绑定，Then 下一个请求即生效（无 5 分钟窗口）；Given 缓存命中，Then 判定 ≤ 5 ms。
- API：内部｜数据：`role_bindings`、缓存｜权限：系统

---

## 14. 能力域：协作（CLB）

### F-CLB-001 发表评论
- 里程碑：M2
- 行为：对记录或单元格发表评论，支持一层线程回复（回复回复时 `root_id` 仍是线程根）；评论是讨论而非数据写入——不改变记录 `version`、不写 `operations`、不推进表 `seq`。评论动作挂在**表**资源上，动作族为 `comment:create`（发表/回复）与 `comment:manage`（改删任意评论、解决任意线程）；单条记录活跃评论上限 1,000。
- 验收：Given 记录被删除，Then 其评论保留且不可新增；Given 每记录活跃评论达 1,000，Then 409 `limit.comment_count_exceeded`（`details.current`/`details.limit`），且不落评论行与审计行；Given 调用者只有 `comment:create`（阅读者），Then 可发表但不能改删他人评论；Given 评论写入成功，Then 审计 `comment.create` 与评论同事务提交。
- API：`POST /v1/records/{record_id}/comments`｜数据：`comments`｜权限：`record:read` + `table:comment:create`

### F-CLB-002 评论查询与状态
- 里程碑：M2
- 行为：按记录列出评论（offset 分页，线程根先于回复），支持已解决标记与软删除；改删需「作者本人**或** `comment:manage`」——`comment:create` 不包含改删他人评论的能力。记录对调用者不可见时一律 404 `comment.not_found`，不用 403 泄露评论仍存在。被 @ 的用户出现在其通知收件箱。
- 验收：Given 评论被删除，Then 默认不返回但审计可查；Given 标记已解决，Then 列表过滤生效；Given 非作者且无 `comment:manage` 改删，Then 403 `perm.denied`；Given 列表带 `cursor`，Then 422 `pagination.cursor_unsupported`（只支持 offset）。
- API：`GET /v1/records/{record_id}/comments`、`PATCH|DELETE /v1/comments/{comment_id}`｜数据：`comments`｜权限：`record:read` + `table:comment:manage`（改删）/ 作者本人

### F-CLB-003 @提及
- 里程碑：M2
- 行为：评论正文中以结构化提及（用户 ID / 组 ID）引用主体并触发站内通知：被提及主体必须对记录有读权限，否则 `notified=false`、不产生通知而正文与 `mentions[]` 原样保留；组按成员逐人判权，只通知有权限者；作者提及自己不产生通知；提及与通知在评论事务内一起提交或一起回滚。M2 交付**最小通知端点**：`GET /v1/notifications`（只返回本人、offset 分页、`unread_only` 时其 `total` 即未读数）与 `POST /v1/notifications:read`（幂等标记已读）；订阅、Webhook 与汇总仍属 M4（F-CLB-006）。
- 验收：Given 提及无权限用户，Then 不产生通知且正文保留文本；Given 被提及者有权限，Then 收到一条未读通知并可标记已读（审计 `notification.read`）；Given 组提及，Then 只通知组内有权限的成员；Given 访问他人或跨租户通知，Then 404 `resource.not_found`。
- API：随评论写入；`GET /v1/notifications`、`POST /v1/notifications:read`｜数据：`mentions`、`notifications`｜权限：`record:read` + `table:comment:create`（提及）/ 本人（收件箱）

### F-CLB-004 变更历史
- 里程碑：M2
- 行为：按记录/表查看字段级变更流水（谁、何时、旧值→新值），事实源是协同 `operations`（一次写入的多条操作共享 `request_id`，不折叠），按 `created_at DESC, seq DESC` 分页，支持时间范围与操作人过滤；记录级 `x-pagination: none`（`limit` 默认 100、上限 1,000），表级 offset。保留窗口是**策略**而非仅清理计划：早于 `history.retention_days`（默认 180，租户可覆盖）的操作即使尚未被清理也不返回，`from` 早于窗口时夹到窗口下界。字段裁剪与记录读同源：不可读字段的条目整体省略，旧值与新值都不下发。
- 验收：Given 一次批量更新 100 条，Then 历史逐条可查且可定位到同一 `request_id`；Given 无读权限字段，Then 该条目整体省略且响应带 `fields_omitted`；Given 目标时刻早于保留窗口，Then 422 `validation.history_unavailable` 并给出 `earliest_restorable_at`/`earliest_restorable_seq`；Given 表级历史带 `cursor`，Then 422 `pagination.cursor_unsupported`。
- API：`GET /v1/records/{record_id}/history`、`GET /v1/tables/{table_id}/history`｜数据：`operations`｜权限：`record:read`

### F-CLB-005 历史恢复
- 里程碑：M2
- 行为：把记录或整表恢复到指定时间点/操作序号（`to_seq` 与 `to_time` 二选一，都给或都不给 422）。记录级恢复**同步**、单事务，返回新记录与 `warnings`；表级恢复**异步**（202 + `table_restore` 任务），worker 在单事务内重放，进度按已重放记录数推进。回放取每个字段在目标点之前（含）最后一条 `cell_write` 的 `after`，只对与当前值不同的字段生成新写入，`version` 继续递增一次；恢复本身是一次新写入并写审计 `history.restore`，不物理回滚日志。不可恢复的字段跳过并进 `warnings`（`field.deleted`/`field.readonly`/`field.forbidden`/`field.required`/`field.invalid`）；表级恢复影响超过 10,000 条记录返回 422 `limit.restore_records_exceeded`，计数在排队前完成，被拒不产生任务。恢复产生的操作以 `broadcast_status=suppressed` 落库，提交后广播一条 `table_changed{reason:"restore"}` 摘要帧，客户端据此刷新。
- 验收：Given 恢复到 T 时刻，Then 记录值等于 T 时刻状态且 `version` 继续递增；Given 期间字段被删除，Then 恢复跳过该字段并给出警告；Given 表级恢复被取消，Then 事务整体回滚、任务 `cancelled`、库里看不到任何写入；Given 影响记录超过 10,000，Then 422 `limit.restore_records_exceeded` 且不产生任务。
- API：`POST /v1/records/{record_id}/history:restore`、`POST /v1/tables/{table_id}/history:restore`｜数据：`operations`、`records`、`jobs`（`type=table_restore`）｜权限：`record:update` / `table:manage`

### F-CLB-006 通知
- 里程碑：M2（最小收件箱，见 F-CLB-003）、M4（订阅/Webhook/汇总）
- 行为：站内通知中心（未读/已读/汇总）+ 出站 Webhook 通知；用户可配置订阅哪些事件（被提及、被分配、我关注的记录变更）。**M2 只交付最小收件箱**：`GET /v1/notifications`（只返回本人、offset 分页、`unread_only` 时 `total` 即未读数）与 `POST /v1/notifications:read`（幂等标记已读），两者已随 M2 发布，端点、数据与权限的完整口径写在 F-CLB-003；订阅、Webhook 与汇总仍属 M4。
- 验收：Given 订阅了记录变更，Then 变更发生后 10 s 内产生一条通知（M4）；Given Webhook 失败，Then 重试 3 次后进入告警事件，不阻塞写入（M4）。
- API（M4）：`GET|POST /v1/notification-subscriptions`｜数据：`notifications`、`notification_subscriptions`｜权限：本人（M2 的两个收件箱端点见 F-CLB-003）

---

## 15. 能力域：数据进出（IOF）

### F-IOF-001 CSV 导入
- 里程碑：M2
- 行为：上传 CSV（multipart），按表头映射字段（`mapping` 键是表头文本、值是字段 ID 或字段名，缺省按字段名匹配），先干跑给出错误报告，确认后写入。干跑用与真实写入完全相同的校验器逐行校验（类型、必填、唯一、关联、行谓词、字段可写性），不写记录、不写操作、不推进表序号，产物是列固定的 `row,column,code,reason` CSV。确认导入是**整次单事务**：任一行失败则整体回滚，取消（`POST /v1/jobs/{job_id}/cancel`）在下一个检查点中止并回滚事务，库里不会留下部分行；提交后写入的操作全部标 `broadcast_status=suppressed`，只发一条 `table_changed{reason:"import"}` 摘要帧。上限在请求阶段判定：单文件 50 MiB（`limit.import_file_bytes`）、数据行 100,000（`limit.import_rows`）。
- 验收：Given 第 500 行类型错误，Then 干跑报告指出行号、列与原因且不写入；Given 确认写入 5 万行，Then 整次单事务提交，任一行失败或取消即整体回滚、库里看不到部分行；Given 文件超过 50 MiB 或行数超过 100,000，Then 413 `limit.import_file_exceeded` / 422 `limit.import_rows_exceeded`，且不产生任务与写入。
- API：`POST /v1/tables/{table_id}/imports`（multipart）、`GET /v1/tables/{table_id}/imports`、`GET /v1/imports/{import_id}`｜数据：`jobs`（`type=import`）、`job_artifacts`、`records`｜权限：`record:create`

### F-IOF-002 导出（CSV / JSON）
- 里程碑：M2
- 行为：按视图或筛选条件（`view_id` 与 `filter` 互斥）导出当前用户可见字段与行，格式 `csv`/`json`/`xlsx`；导出走异步任务，提交前先解析并探测一行，非法 filter/format 与不可读字段在请求线程内返回 4xx、不建任务；产物由统一产物端点 `GET /v1/artifacts/{artifact_id}/content` 流式下载（不经签名 URL），产物保留 7 天，过期后下载返回 410 `artifact.expired`，任务详情仍可查但 `download_url` 为空。导出保留存储形态（关联是目标记录 ID，人员是用户 ID，选项是选项 ID），行谓词与字段裁剪全部施加。
- 行为（续）：导出写自己的业务审计 `export.submit`/`export.succeed`/`export.fail`/`export.expire`（资源类型 `export`，资源 id 是任务 id），与任务基座的 `job.*` 并存：提交记表/格式/视图/选中字段数与筛选，成功记行数与产物 id，失败只记错误码不记消息，产物 7 天过期由维护扫描记一条 `export.expire`。字段投影与按视图取数共用同一字段裁剪出口（`views.EffectiveRead`），导出不另写一套 mask。
- 验收：Given 导出 10 万行，Then 任务状态与进度可查询且不阻塞其他请求；Given 一次成功导出，Then 审计里有且仅有一条 `export.submit` 与一条 `export.succeed`，产物过期后再有一条 `export.expire`；Given 导出因权限失败，Then 审计记 `export.fail` 且摘要只含错误码；Given 用户对某字段无读权限，Then 导出文件中不含该列；Given 同时传 `view_id` 与 `filter`，Then 422 `validation.invalid` 且不建任务；Given 产物超过 7 天，Then 下载 410 `artifact.expired`。
- API：`POST /v1/tables/{table_id}/exports`、`GET /v1/tables/{table_id}/exports`、`GET /v1/exports/{export_id}`、`GET /v1/artifacts/{artifact_id}/content`｜数据：`jobs`（`type=export`）、`job_artifacts`｜权限：`record:read`（视图导出另需 `view:read`）

### F-IOF-003 Excel（xlsx）导入导出
- 里程碑：M2
- 行为：导出为 xlsx：单工作表、首行字段名并加粗，数字写数值单元格、日期写日期单元格并带 `yyyy-mm-dd`/`yyyy-mm-dd hh:mm:ss` 格式、复选框写布尔、其余仍是字符串（文本不转数值，`00123` 保持文本）；列宽按表头与前 200 行内容估算（CJK 记两列），夹在 6–60 字符。导入 xlsx 复用 CSV 的映射、干跑与整次单事务写入流程，只有解析层不同：单工作表自动选择，多工作表**必须指定 `sheet`**，空行整体跳过，单元格按字段类型解释（Excel 日期序列按 1904/1900 系统换算）。
- 验收：Given 导入含多工作表的 xlsx 且未传 `sheet`，Then 422 `validation.sheet_required`（`details.sheets` 列出工作表）且不产生任务；Given `sheet` 指向不存在的工作表，Then 422 `validation.invalid`；Given 导出 5 万行，Then 单文件可下载且数字/日期/布尔保持原生类型、文本不被转成数字、列宽已按内容设置。
- API：同 F-IOF-001/002（`format=xlsx`、导入的 `sheet` 参数）｜数据：`jobs`（`type=import`/`type=export`）、`job_artifacts`｜权限：同上

### F-IOF-004 公开表单提交
- 里程碑：M3
- 行为：表单可开启公开提交（无需登录），提交写入对应数据表；字段校验、必填、选项与视图一致；提交者身份可匿名或要求登录。
- 验收：Given 表单要求登录，Then 匿名提交 401；Given 提交内容超限，Then 422 且不回显其他记录；Given 表单被关闭，Then 提交 403 `form.closed`。
- API：`POST /v1/public/forms/{form_id}/submissions`、`GET /v1/public/forms/{form_id}`｜数据：`views.config.form`、`records`｜权限：匿名（受表单开关约束）

### F-IOF-005 表单提交限制
- 里程碑：M3
- 行为：可配置限填一次、总提交上限、开放时间窗；限填一次以身份或指纹（IP + UA 哈希）判定，均记审计。
- 验收：Given 同一身份二次提交，Then 409 `form.already_submitted`；Given 达到总上限，Then 403 `form.limit_reached`。
- API：随 F-IOF-004｜数据：`form_submissions`｜权限：匿名

### F-IOF-006 导入导出任务管理
- 里程碑：M2
- 行为：导入、导出、审计异步导出、表级恢复与搜索重建共用同一任务基座（`jobs` + `job_artifacts` + 带租约的 worker 池 + 本地 `ARTIFACT_DIR`）。状态机 `pending → running → succeeded/failed/cancelled`，外加 `pending → expired`（维护扫描）；终态是最终状态、不回 pending，非法迁移在 Go 与 SQL 两侧同时拒绝。取消排队任务立即 `cancelled`；取消运行中任务只登记请求，由 handler 在检查点退出并回滚自己的事务（导入整体回滚、导出删除本次产物），事务提交后才落 `cancelled`，不在本进程执行的任务返回 409 `job.not_cancellable`。重试只对 `failed` 且 `attempt < max_attempts` 生效，生成**新任务**（原记录保持 `failed`），否则 409 `job.not_retryable`。产物 7 天过期：保留行、删除字节，下载 410 `artifact.expired`，未知或跨租户 404 `artifact.not_found`；终态任务记录 30 天后清理。维护扫描产生的两个终态原因由 `GET /v1/jobs/{job_id}` 的 `error.code` 暴露：排队超 30 天被置 `expired` 的任务是 `job.expired`，worker 停止续租被回收后置 `failed` 的任务是 `job.lease_expired`。导入与导出各自写 `import.*` 与 `export.*` 业务审计（见 F-IOF-002），与 `job.*` 并存。worker 默认 2 个、单租户并发 1。
- 验收：Given 取消运行中的导入，Then 事务整体回滚、任务 `cancelled`、库里没有部分行；Given 取消运行中的导出，Then 本次尝试的产物（行与文件）被删除并写 `job.cancel` 审计；Given 对终态任务取消或重试，Then 409 `job.not_cancellable` / `job.not_retryable`；Given 产物过期，Then 410 `artifact.expired`，未知或跨租户 404 `artifact.not_found`；Given worker 崩溃留下 `running`，Then 租约到期后由维护扫描回收（重排或 `failed`），业务数据以事务提交为准。
- API：`GET /v1/tables/{table_id}/imports`、`GET /v1/tables/{table_id}/exports`、`GET /v1/jobs/{job_id}`、`POST /v1/jobs/{job_id}/cancel`、`POST /v1/jobs/{job_id}/retry`、`GET /v1/artifacts/{artifact_id}/content`｜数据：`jobs`、`job_artifacts`｜权限：`record:read` / `record:create`

---

## 16. 能力域：工作流（FLW）

### F-FLW-001 定义工作流
- 里程碑：M4
- 行为：在工作流画布中定义触发器 + 节点序列；节点类型含动作、条件分支、延迟、循环；保存即校验连通性与必填配置。
- 验收：Given 存在孤立节点，Then 保存失败并定位节点；Given 引用了已删除字段，Then 保存失败并提示修复。
- API：`POST|GET /v1/apps/{app_id}/workflows`、`GET|PATCH|DELETE /v1/workflows/{workflow_id}`｜数据：`workflows`｜权限：`workflow:manage`

### F-FLW-002 触发器
- 里程碑：M4
- 行为：支持 记录创建 / 记录更新（可指定字段） / 定时（cron） / 入站 Webhook；触发器按表维度注册，重复注册去重。
- 验收：Given 定时表达式非法，Then 422；Given 入站 Webhook 命中，Then 仅触发一次（幂等键去重）。
- API：`PUT /v1/workflows/{workflow_id}/trigger`、`POST /v1/hooks/{hook_id}`（入站）｜数据：`workflows.triggers`、`webhook_hooks`｜权限：`workflow:manage` / 匿名（带签名）

### F-FLW-003 动作节点
- 里程碑：M4
- 行为：更新记录、创建记录、发送站内通知、发送出站 HTTP 请求、调用 AI 动作（M5）；动作参数支持引用上游输出（模板表达式）。
- 验收：Given 模板引用不存在的输出，Then 保存期即报错；Given HTTP 动作返回 5xx，Then 按重试策略重试并记录响应摘要。
- API：随 F-FLW-001｜数据：`workflow_nodes`｜权限：`workflow:manage`

### F-FLW-004 条件分支
- 里程碑：M4
- 行为：按记录字段或上游输出做条件判断，支持 if/else-if/else 与并行分支；分支内可嵌套动作。
- 验收：Given 条件命中 else-if，Then 只执行对应分支；Given 两分支都执行写操作，Then 顺序确定且各自产生审计。
- API：随 F-FLW-001｜数据：`workflow_nodes`｜权限：`workflow:manage`

### F-FLW-005 运行与重试
- 里程碑：M4
- 行为：每次运行生成 `run` 记录与逐节点日志；失败按指数退避重试（默认 3 次），超过则标记失败并产生告警事件。
- 验收：Given 节点失败重试成功，Then run 标记 succeeded 并保留重试轨迹；Given 全部重试失败，Then 产生告警事件且不影响其他运行。
- API：`GET /v1/workflows/{workflow_id}/runs`、`GET /v1/runs/{run_id}`、`POST /v1/runs/{run_id}/retry`｜数据：`workflow_runs`、`workflow_run_nodes`｜权限：`workflow:read`

### F-FLW-006 启停与并发控制
- 里程碑：M4
- 行为：工作流可启用/停用；同一工作流并发运行数可配（默认 1，串行）；超限排队而非丢弃。
- 验收：Given 停用后触发，Then 不产生 run 并记录 `skipped`；Given 并发超限，Then 排队且最终全部执行。
- API：`POST /v1/workflows/{workflow_id}:enable`、`POST /v1/workflows/{workflow_id}:disable`｜数据：`workflows.status`｜权限：`workflow:manage`

---

## 17. 能力域：仪表盘（DSH）

### F-DSH-001 创建仪表盘
- 里程碑：M4
- 行为：在应用内创建仪表盘，添加组件并布局；组件配置保存为结构化 JSON。
- 验收：Given 组件数超上限，Then 409；Given 仪表盘无组件，Then 允许保存但前端提示空态（后端返回空数组）。
- API：`POST|GET /v1/apps/{app_id}/dashboards`、`GET|PATCH|DELETE /v1/dashboards/{dashboard_id}`｜数据：`dashboards`、`widgets`｜权限：`dashboard:manage`

### F-DSH-002 图表组件
- 里程碑：M4
- 行为：指标卡、柱状图、折线图、饼图、表格；每个组件声明数据源（表/视图）、维度、度量与聚合方式。
- 验收：Given 度量字段非数值，Then 保存失败并提示；Given 组件引用视图，Then 结果遵循视图筛选与用户行级权限（取交集）。
- API：`POST /v1/dashboards/{dashboard_id}/widgets`、`PATCH|DELETE /v1/widgets/{widget_id}`｜数据：`widgets`｜权限：`dashboard:manage`

### F-DSH-003 组件取数
- 里程碑：M4
- 行为：按组件配置聚合查询，返回序列化数据点；结果按用户权限裁剪，并支持时间范围与筛选变量。
- 验收：Given 用户只有部分行可见，Then 图表数值只统计其可见行；Given 数据量过大，Then 按预聚合或限制维度基数（返回 `truncated` 标记）。
- API：`GET /v1/widgets/{widget_id}/data`｜数据：`records`（只读）｜权限：`record:read`

### F-DSH-004 仪表盘共享与权限
- 里程碑：M4
- 行为：仪表盘可共享给主体；只读用户只能看不能改；无权限用户在列表中不可见。
- 验收：Given 只读用户 PATCH，Then 403；Given 撤销共享，Then 立即不可见。
- API：`PATCH /v1/dashboards/{dashboard_id}/sharing`｜数据：`role_bindings`｜权限：`dashboard:manage`

---

## 18. 能力域：智能（AIX）

### F-AIX-001 AI Provider 配置
- 里程碑：M5
- 行为：以 Provider 抽象接入外部模型（端点、模型名、密钥引用、超时、配额）；密钥只从环境变量或密文配置读取，不随接口返回。
- 验收：Given 未配置任何 Provider，Then 所有 AI 能力返回 501 且其他功能不受影响；Given Provider 不可达，Then 动作失败并降级，不阻塞写入。
- API：`GET|PUT /v1/admin/ai/providers`、`POST /v1/admin/ai/providers/{id}:test`｜数据：`ai_providers`｜权限：`platform_admin`

### F-AIX-002 AI 字段动作
- 里程碑：M5
- 行为：对选中记录批量执行 分类 / 提取 / 摘要 / 翻译，结果写回目标字段（或返回预览）；动作幂等键防重复计费。
- 验收：Given 批量 1,000 条，Then 分批执行并返回逐条状态；Given 结果不符合目标字段类型，Then 该条失败并保留原值。
- API：`POST /v1/tables/{table_id}/ai:run`（`action`、`records[]`、`target_field`）｜数据：`ai_runs`、`records`｜权限：`record:update` + AI 开关

### F-AIX-003 智能问答（只读）
- 里程碑：M5
- 行为：自然语言问题转为受权限约束的查询，返回答案与引用记录；不做写操作，不返回无权限数据。
- 验收：Given 问题涉及无权限字段，Then 拒绝并说明；Given 问题需要聚合，Then 走聚合接口而非全表扫描。
- API：`POST /v1/apps/{app_id}/ai:ask`｜数据：`records`（只读）｜权限：`record:read`

### F-AIX-004 AI 功能开关与额度
- 里程碑：M5
- 行为：按租户开关 AI 能力、设置月度调用额度；超额拒绝并提示，不排队不扣费。
- 验收：Given 额度耗尽，Then 429 `limit.ai_quota_exceeded`；Given 关闭开关，Then 501 `ai.disabled`。
- API：`GET|PATCH /v1/admin/ai/settings`｜数据：`configs`｜权限：`tenant_admin` / `platform_admin`

---

## 19. 能力域：页面（PGE）

### F-PGE-001 创建页面
- 里程碑：M5
- 行为：应用内创建页面（面向使用者的界面单元），页面由组件树描述；页面不复制数据，只引用表/视图/仪表盘。
- 验收：Given 页面引用的资源被删除，Then 发布校验失败并定位组件；Given 页面数量超限，Then 409。
- API：`POST|GET /v1/apps/{app_id}/pages`、`GET|PATCH|DELETE /v1/pages/{page_id}`｜数据：`pages`｜权限：`page:manage`

### F-PGE-002 页面组件
- 里程碑：M5
- 行为：组件类型含 表格、表单、文本、按钮、指标卡；组件绑定数据源与操作（按钮可触发工作流）。
- 验收：Given 按钮触发的操作超出访问者权限，Then 运行时拒绝而非静默失败；Given 组件绑定不存在的视图，Then 保存失败。
- API：`PUT /v1/pages/{page_id}/components`｜数据：`pages.components`｜权限：`page:manage`

### F-PGE-003 页面权限与发布
- 里程碑：M5
- 行为：页面可发布给指定主体；访问者只看到被授权的页面与组件；发布产生版本快照，可回滚。
- 验收：Given 未发布页面，Then 非管理员访问 404；Given 回滚到上一版本，Then 组件配置与权限快照一并恢复。
- API：`POST /v1/pages/{page_id}:publish`、`POST /v1/pages/{page_id}:rollback`、`PATCH /v1/pages/{page_id}/sharing`｜数据：`page_versions`｜权限：`page:manage`

---

## 20. 能力域：平台管理（PLT）

### F-PLT-001 配置读写
- 里程碑：M1
- 行为：平台管理员读写全局配置与租户覆盖；读取返回生效值与来源（默认/租户覆盖）；写入即热生效。
- 验收：Given 修改限额，Then 后续请求立即按新值判定且无需重启；Given 非法配置项，Then 422 并回滚整次写入。
- API：`GET|PUT /v1/admin/config`、`GET|PUT /v1/admin/tenants/{tenant_id}/config`｜数据：`configs`｜权限：`platform_admin` / `tenant_admin`

### F-PLT-002 配置热更新与广播
- 里程碑：M1
- 行为：配置变更写库后通过 PG `LISTEN/NOTIFY` 通知各实例刷新缓存；变更前后值进审计；提供配置版本与回滚。
- 验收：Given 两实例运行，Then 变更在 1 s 内两实例均生效；Given 回滚到上一版本，Then 生效值与审计一致。
- API：`GET /v1/admin/config/versions`、`POST /v1/admin/config:rollback`｜数据：`config_versions`｜权限：`platform_admin`

### F-PLT-003 功能开关
- 里程碑：M1（开关读写与审计）、M3+（端点门控）
- 行为：按租户开关能力（AI、工作流、仪表盘、公开表单、xlsx 导入导出）；开关的生效值可读、变更进审计，平台管理员写全局值、租户管理员只读生效值。
- 端点门控（D15 裁决，2026-12）：M2 没有任何端点可以挂开关（工作流与 AI 属 M3+，xlsx 导入导出已交付且规格未要求门控），因此「关闭时相关端点返回 501 并带 `feature` 名」的语义**随 M3+ 首个需要门控的端点一起交付**，交付时该端点自己的路由挂门控并补这条验收。原先零生产调用方的 `configsvc.RequireFeature` 中间件已删除：留一个没有调用方的中间件会让文档承诺一个二进制里不存在的开关效果。
- 验收：Given 平台管理员关闭工作流，Then 开关生效值立即变为关闭且写入进审计；Given 租户管理员读取开关，Then 只返回该租户的生效值。端点 501 的验收随 M3+ 门控端点交付。
- API：`GET|PUT /v1/admin/features`｜数据：`configs`｜权限：`platform_admin` / `tenant_admin`

### F-PLT-004 限额与用量
- 里程碑：M1（限额）、M2（用量报表）；`GET /v1/admin/usage` 已随 M2 交付，`GET|PUT /v1/admin/limits` 随 M1。
- 行为：维护每租户的应用/表/字段/记录/连接/速率限额与实时用量；超限时给出明确错误码与当前用量。
- 验收：Given 记录数达上限，Then 写入 409 `limit.record_count_exceeded` 并附当前值与上限；Given 用量统计，Then 与真实计数误差 ≤ 1%（允许异步校准）。
- API：`GET /v1/admin/usage`、`GET|PUT /v1/admin/limits`｜数据：`usage_counters`｜权限：`tenant_admin` / `platform_admin`

### F-PLT-005 审计查询
- 里程碑：M2（审计查询与同步 CSV 导出已随 M1 提供；异步导出复用 M2 任务框架）
- 行为：按时间、操作者、资源、动作查询审计；导出为 CSV；审计不可修改、不可删除（仅按保留期归档）。同步导出有 10 万行 / 64 MB 上限，超出后走 `POST /v1/admin/audit/exports` 的 `audit_export` 任务：复用同一任务基座与产物端点（产物 7 天过期、过期 410），过滤条件在提交时按调用者身份定型，租户管理员不能通过请求体扩大范围。
- 验收：Given 查询某记录的全部改动，Then 返回完整链路且包含 `request_id`；Given 同步导出超出行数或体积上限，Then 改由异步任务产出同样行的 CSV；Given 异步产物过期，Then 下载 410 `artifact.expired`；Given 尝试删除审计，Then 无接口可用。
- API：`GET /v1/admin/audit`、`GET /v1/admin/audit/export`、`POST /v1/admin/audit/exports`（202 + Job）｜数据：`audit_logs`、`jobs`（`type=audit_export`）、`job_artifacts`｜权限：`tenant_admin` / `platform_admin`

### F-PLT-006 告警事件
- 里程碑：M1
- 行为：不可回退错误、写失败、备份失败、Webhook 连续失败等产生告警事件（级别、来源、摘要、上下文），落库保留并可查询/确认。
- 验收：Given 连续 3 次写失败，Then 产生一条 aggregated 告警而非 3 条噪音；Given 确认告警，Then 记录确认人与时间。
- API：`GET /v1/admin/alerts`、`POST /v1/admin/alerts/{alert_id}:ack`｜数据：`alerts`｜权限：`platform_admin` / `tenant_admin`

### F-PLT-007 运维诊断
- 里程碑：M1（健康检查）、M3（诊断包）
- 行为：健康检查（存活/就绪/依赖状态）；诊断接口返回版本、迁移版本、连接池、队列积压、慢查询摘要；可生成脱敏诊断包。
- 验收：Given 数据库不可用，Then readiness 返回 503 且 liveness 仍 200（避免无谓重启）；Given 生成诊断包，Then 不含令牌、密码与字段明文。
- API：`GET /healthz`、`GET /readyz`、`GET /v1/admin/diagnostics`、`POST /v1/admin/diagnostics/bundles`｜数据：指标｜权限：无（健康检查）/ `platform_admin`（诊断）

### F-PLT-008 备份与恢复
- 里程碑：M3
- 行为：定时逻辑备份（PG dump + 配置），保留策略可配；恢复走独立命令与校验，不在线覆盖运行库。
- 验收：Given 备份任务失败，Then 产生告警事件并保留上次成功备份；Given 恢复演练，Then 校验行数与应用可用性通过后才切换。
- API：`GET /v1/admin/backups`、`POST /v1/admin/backups:run`｜数据：`backups`｜权限：`platform_admin`

### F-PLT-009 事件订阅与 API Key
- 里程碑：M3
- 行为：租户可创建 API Key（作用域受限、可轮换）与事件订阅（记录创建/更新/删除、结构变更），出站 Webhook 带签名与重试。
- 验收：Given 订阅目标 5xx，Then 指数退避重试 3 次后进告警；Given Key 被吊销，Then 立即 401 且不可恢复。
- API：`GET|POST /v1/api-keys`、`DELETE /v1/api-keys/{key_id}`、`GET|POST /v1/event-subscriptions`｜数据：`api_keys`、`event_subscriptions`｜权限：`tenant_admin`

### F-PLT-010 插件扩展点登记
- 里程碑：M5
- 行为：登记可用的扩展点（仪表盘组件、工作流节点、AI 动作），只登记元数据与调用约定，不实现装载与沙箱执行。
- 验收：Given 登记重复 ID，Then 409；Given 扩展点被删除，Then 引用它的组件保存失败并提示。
- API：`GET|POST /v1/admin/extensions`、`DELETE /v1/admin/extensions/{ext_id}`｜数据：`extensions`｜权限：`platform_admin`

---

## 21. 里程碑 × 能力域矩阵

| 能力域 | M1 | M2 | M3 | M4 | M5 |
|---|---|---|---|---|---|
| ID 身份与租户 | ● | | | | ○(OIDC) |
| MDL 数据模型 | ● | ○(关联/查找) | ○(公式) | | |
| REC 记录与查询 | ● | ○(搜索/聚合) | | | |
| COL 实时协同 | ● | ○(字符级) | | | |
| VEW 视图 | ●(表格) | ●(全类型) | | | |
| PRM 权限 | ● | ○(视图级) | | | |
| CLB 协作 | | ●(评论/历史/最小收件箱) | | ○(通知订阅/Webhook/汇总) | |
| IOF 数据进出 | | ●(CSV/JSON/xlsx) | ●(表单) | | |
| FLW 工作流 | | | | ● | |
| DSH 仪表盘 | | | | ● | |
| AIX 智能 | | | | | ● |
| PGE 页面 | | | | | ● |
| PLT 平台管理 | ●(配置/审计查询/告警/诊断) | ○(审计导出/用量) | ●(备份/订阅) | | ●(扩展点) |

## 22. 端点总览

完整定义（参数、Schema、响应码）见 `docs/api/openapi.yaml`。此处只列资源族：

| 资源族 | 端点 |
|---|---|
| 认证 | `POST /v1/auth/login`、`/refresh`、`/logout`、`GET /v1/auth/me`、OIDC `/authorize`、`/callback` |
| 租户与用户 | `/v1/tenants`、`/v1/users`、`/v1/groups`、`/v1/groups/{id}/members` |
| 应用与表 | `/v1/apps`、`/v1/apps/{app_id}/tables`、`/v1/tables/{table_id}` |
| 字段 | `/v1/tables/{table_id}/fields`、`/fields/{field_id}`、`/fields/reorder` |
| 记录 | `/v1/tables/{table_id}/records`、`/records/{record_id}`、`/records:batchCreate|batchUpdate|batchDelete`、`/records:query`、`/records:aggregate`、`/records:search` |
| 视图 | `/v1/tables/{table_id}/views`、`/v1/views/{view_id}`、`/views/{view_id}/records`、`/views/{view_id}/form`、`/views/{view_id}/sharing` |
| 视图共享 | `/v1/views/{view_id}/sharing/tokens`、`/sharing/tokens/{token_id}`、`GET /v1/shared/views/{token}/records`（需登录，令牌只解锁视图） |
| 权限 | `/v1/apps/{app_id}/roles`、`/role-bindings` |
| 协作 | `/v1/records/{record_id}/comments`、`/comments/{id}`、`/records/{record_id}/history`、`/tables/{table_id}/history`、`/records/{record_id}/history:restore`、`/tables/{table_id}/history:restore`、`/notifications`、`/notifications:read` |
| 数据进出 | `/v1/tables/{table_id}/imports`、`/imports/{import_id}`、`/v1/tables/{table_id}/exports`、`/exports/{export_id}`、`/v1/public/forms/{form_id}`、`/submissions` |
| 任务与产物 | `/v1/jobs/{job_id}`、`/jobs/{job_id}/cancel`、`/jobs/{job_id}/retry`、`GET /v1/artifacts/{artifact_id}/content`（流式下载，过期 410） |
| 工作流 | `/v1/apps/{app_id}/workflows`、`/v1/workflows/{id}`、`/runs`、`/v1/hooks/{hook_id}` |
| 仪表盘 | `/v1/apps/{app_id}/dashboards`、`/v1/dashboards/{id}/widgets`、`/v1/widgets/{id}/data` |
| 智能 | `/v1/tables/{table_id}/ai:run`、`/v1/apps/{app_id}/ai:ask`、`/v1/admin/ai/*` |
| 页面 | `/v1/apps/{app_id}/pages`、`/v1/pages/{id}`、`/pages/{id}:publish` |
| 平台 | `/v1/admin/config`、`/features`、`/limits`、`/usage`、`/audit`、`/audit/export`、`/audit/exports`、`/alerts`、`/diagnostics`、`/backups`、`/extensions` |
| 搜索运维 | `POST /v1/admin/search:reindex`（202 + Job，按租户全量重建） |
| 协同 | WebSocket `/v1/collab`（不在 OpenAPI 内，见 `docs/api/collab-protocol.md`） |

## 23. 变更记录

| 版本 | 变更 |
|---|---|
| 0.1 | 初稿：13 个能力域、94 条功能条目、5 个里程碑、API 与限额约定 |