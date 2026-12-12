# 实时协同协议（WebSocket）

协同通道独立于 REST，不在 `docs/api/openapi.yaml` 描述。决策背景见
`docs/adr/0002-server-authoritative-collaboration.md`；实现见 `internal/collab`。

M1 的广播是**进程内、单实例**实现（单实例约束与替换 Publisher 的做法见 `docs/adr/0002-server-authoritative-collaboration.md`）：多实例部署时，同一表的两个
客户端若连到不同实例，只有通过 `resume` 才能拿到对方实例写入的增量。

## 建连与握手

```
GET /v1/collab?table_id=<id>[&access_token=<token>]
Authorization: Bearer <access_token>
Upgrade: websocket
```

令牌可放在 `Authorization: Bearer` 头或查询参数 `access_token`（浏览器无法为 WebSocket 握手设置自定义头）；
访问日志只记录路径，不记录查询串。

握手在**协议升级之前**完成全部校验，任何失败都返回普通 HTTP 错误（不升级、不发 `hello`）：

| 情形 | HTTP | `error.code` |
|---|---|---|
| 缺少令牌 | 403 | `auth.token_missing` |
| 令牌无效/过期/纪元不符 | 403 | `auth.token_invalid` |
| 租户已挂起 | 403 | `tenant.suspended` |
| 表不存在、已删除、属于其它租户 | 403 | `resource.not_found` |
| 没有该表的读权限 | 403 | `perm.denied` |
| 租户协同连接数达到 `limit.collab_connections` | 429 | `limit.rate_exceeded`（带 `Retry-After: 1`） |

令牌类失败在这里统一返回 403 而不是 401：协同端点的契约是「失败一律不升级」，客户端据此决定不重试
还是刷新令牌；REST 端点仍按平台约定返回 401。

握手成功的第一个服务端帧是 `hello`；客户端在收到 `hello` 之前发送的业务帧被忽略并记日志。

```json
{"type":"hello","table_id":"01J...","seq":12,"session_id":"01J...","heartbeat_seconds":20,"resume_max_ops":10000}
```

`seq` 是握手瞬间的表序号：客户端据此判断自己是否漏收。

`resume_max_ops` 是断线补齐的增量上限，取自 configsvc 配置 `collab.resume_max_ops`（默认 10000 条，
代码常量 `collab.DefaultResumeMaxOps`），不是客户端可协商的值。

## 消息

所有帧都是单个 JSON 文本消息，必有 `type`；可选 `id`（客户端生成的请求关联 ID，`op` 的幂等键也用它）。

### 客户端 → 服务端

| type | 载荷 | 说明 |
|---|---|---|
| `op` | `{id?, record_id, field_id, base_version, value?, text_update?}` | 单元格写入意图；`id` 存在时同表同操作者只生效一次。文本字段带 `text_update`（base64 Yjs V1 update）时按字符级 CRDT 合并，`value` 只在降级时用作段落级合并的输入 |
| `text_state` | `{record_id, field_id, state_vector?}` | 文本补齐：`state_vector` 是客户端已有状态（base64），缺省表示要全量 |
| `resume` | `{since}` | 断线补齐：`since` 是最后收到的序号 |
| `presence` | `{state}` | `active` 或 `away`；瞬时状态，不落库 |
| `cursor` | `{record_id, field_id, offset}` | 光标；瞬时状态，按连接与单元格节流 |

### 服务端 → 客户端

| type | 载荷 | 说明 |
|---|---|---|
| `hello` | `{table_id, seq, session_id, heartbeat_seconds, resume_max_ops}` | 建连确认 |
| `op_applied` | `{seq, record_id, field_id, value, previous_value, overwritten, version, actor_id, op_id?, merge_report?, text_update?}` | 写入生效并已广播（含发起者）；`text_update` 是文本写入的增量（base64），其它客户端据此更新本地文档 |
| `record_deleted` | `{seq, record_id, version, actor_id}` | 记录被删除 |
| `record_restored` | `{seq, record_id, version, actor_id}` | 记录被恢复 |
| `conflict` | `{record_id, field_id, reason, current_version, current_value}` | 无法裁决：`reason` 为 `record_deleted` 或 `base_version_ahead` |
| `error` | `{code, message, id?, details?}` | 单条帧失败，连接保持（协议级错误除外） |
| `ops` | `{ops[], has_more}` | `resume` 的增量分块，每块 ≤ 500 条 |
| `snapshot_required` | `{since, oldest_seq}` | 增量已超出保留窗口，随后发送分块快照 |
| `snapshot` | `{records[], seq, chunk, total_chunks}` | 分块快照，`seq` 是快照基线；`records[]` 与 REST 记录同形（含 `can_write` / `fields_writable`，ADR-0017） |
| `text_update` | `{record_id, field_id, update, state_vector, seq, version, warnings?}` | `text_state` 的增量答复；空的 `update` 表示已是最新 |
| `text_snapshot` | `{record_id, field_id, update, state_vector, seq, version, warnings?}` | `text_state` 的全量答复，客户端应以它**替换**本地文档 |
| `presence` | `{users[{user_id, state}], at}` | 在线状态聚合，仅在变化时广播 |
| `cursor` | `{user_id, record_id, field_id, offset}` | 其它用户的光标 |
| `view_op` | `{view_id, table_id, version, config, actor_id, at}` | 视图配置变更（独立版本空间，不占表 `seq`），见「视图配置通道」 |
| `view_deleted` | `{view_id, table_id, version, actor_id, at}` | 视图被删除；`version` 是删除前最后的版本 |

`ops[].` 的元素与广播帧同形（`op_applied` / `record_deleted` / `record_restored` 的载荷），客户端按 `seq`
去重即可。

## 写入语义

- 处理顺序：消息大小与入站速率 → 字段存在且属于本表 → 表 `update` 与字段写权限 → 行级可写 → 定位记录 →
  裁决 → `records.ApplyCell`（单事务写值/版本/序号/操作/审计）→ 按序号广播。协同不另建 SQL 写路径。
- 不可合并类型后写胜（ADR-0002）：`op_applied.overwritten=true` 时 `previous_value` 是被覆盖的值，
  该值同时写入审计（`record.update` 的 `before_summary.previous_value`）。
- 文本字段的合并分两条路径：
  - **字符级 CRDT**（推荐）：`op` 带 `text_update`。服务端把它应用进该单元格的 Yjs 文档，渲染成文本后
    以一次普通 `cell_write` 写回，再把该增量按序号广播。并发插入/删除任意位置都收敛，不静默丢输入。
    文档粒度是单元格（每个 `(table, record, field)` 一个文档），详见 `docs/crdt.md`。
  - **段落级三段合并**（仅降级/旧客户端）：`op` 只带 `value` 时，以 `base_version` 的值为基线、服务端
    当前值为另一方、客户端新值应用，未冲突段落取客户端改动，同一段落双方都改时保留服务端值并计入
    `merge_report.conflicts`。合并结果作为**一次**单元格写入，版本只加一。`base_version` 落后于服务端
    当前版本不算降级——那正是合并要处理的并发；只有基线不可得（历史被清理、字段不可读、记录已删除、
    值不是文本）或 `base_version` 超前时才降级为后写胜，并在 `merge_report.degraded` 与
    `degraded_reason` 中说明。
- 一次文本写入结果只产生一个版本号与一个序号，两条路径都一样。文本写成功后，该单元格的旧字符历史
  不再作为新值的基线（段落级写会直接丢弃它），下一条 `text_update` 从渲染后的值重新播种。

```json
{"type":"op_applied","seq":13,"record_id":"01J...","field_id":"01J...","value":"a\nb",
 "previous_value":"a","overwritten":false,"version":7,"actor_id":"01J...","op_id":"c1",
 "merge_report":{"conflict_count":1,"conflicts":[{"paragraph":1,"base":"x","client":"y","server":"z"}]}}
```

`merge_report` 只在发起者收到的第一帧里出现（它描述一次合并的瞬时结果，不落库）；重复投递同一 `op.id` 时
返回首次结果的 `duplicate=true` 与首次 `seq`/`version`，不再分配序号、不再广播、不带 `merge_report`。

### 幂等与错误

- 同表、同操作者、同 `op.id` 只生效一次；重复投递返回首次结果，不分配新序号。
- `error` / `conflict` 只影响该帧，连接保持；随后合法的 `op` 仍可成功。
- 协议级错误才断开：消息超过 `collab.message_bytes`（1009 `message too big`）、入站速率超过
  `collab.inbound_per_second`（1008 `policy violation`）、发送队列超限（1013 `try again later` +
  `error{collab.backpressure}`）。

## 字符级文本合并（CRDT）

文本单元格的事实源是 Yjs 文档（`text_crdt` + `text_crdt_updates`），`records.data` 里的文本是渲染快照。
帧里所有 update / state_vector 都是 **base64** 编码的 Yjs V1 二进制，因此可与非 Go 客户端（yjs、yrs）
互通。

写入：

```json
{"type":"op","id":"c1","record_id":"01J...","field_id":"01J...","base_version":7,
 "text_update":"AQGVsbG8A"}
```

- 服务端对同一单元格的文本 op 串行处理（进程内文档锁），客户端不必自己保证顺序；`op.id` 仍是幂等键。
- 权限、行谓词、必填/类型/唯一/长度校验、记录软删校验、版本、序号、`operations` 与审计都走同一条
  `records.ApplyCell`：被拒绝时不会留下只存在于文档里的字符。
- 写成功后按序号广播 `op_applied`，其中 `value` 是渲染后的文本、`text_update` 是本次增量：

```json
{"type":"op_applied","seq":14,"record_id":"01J...","field_id":"01J...","value":"hello world",
 "previous_value":"hello","overwritten":false,"version":8,"actor_id":"01J...","op_id":"c1",
 "merge_report":{"conflict_count":0,"conflicts":[]},"text_update":"AQGVsbG8gd29ybGQA"}
```

- 其它在线客户端应把 `text_update` 应用进本地 Yjs 文档；只理解 `value` 的客户端仍能正确显示。

补齐（断线重连）：

```json
{"type":"text_state","record_id":"01J...","field_id":"01J...","state_vector":"AQGVsbG8A"}
```

- 服务端回 `text_update`（只含该状态向量之后的部分；`update` 为空表示已是最新）或 `text_snapshot`
  （完整文档）。`text_snapshot` 的语义是**替换**本地文档，不是 merge。
- 取全量的条件：没有带 `state_vector`；服务端不得不重建该文档（丢基线、状态损坏、与 `records.data`
  分歧）；或增量超过 512 KiB（落后过多）。
- `text_state` 需要记录可读且字段可读；它只在首次播种时写 `text_crdt` 基线，不产生 `operations`、
  不推进表序号。记录级 `resume`/`snapshot` 与文本补齐互不替代：前者对齐记录值，后者对齐字符历史。

降级：文档不可用时写入仍成功，`merge_report` 带 `degraded=true`、`degraded_reason`（`snapshot_missing`、
`state_corrupt`、`state_diverged`、`baseline_unavailable`）与 `warnings`，并写一条来源为
`collab.text_crdt` 的告警。同时带了 `value` 的 op 会回落到段落级合并，保住这次写入。详见 `docs/crdt.md`。

## 视图配置通道

视图配置（`PATCH /v1/views/{id}`、表单小节写 `PATCH /v1/views/{id}/form`、`DELETE /v1/views/{id}`）
复用同一条连接与同一套入站限额，但走**独立版本空间**：序号是 `views.version`，不占表 `seq`、
不写 `operations`、不进入 `resume` 游标（spec D2.9/D5.6）。

```json
{"type":"view_op","view_id":"01J...","table_id":"01J...","version":7,
 "config":{"row_height":"tall","fields":[{"field":"01J...","hidden":false}],"group":["01J..."],"form":{}},
 "actor_id":"01J...","at":"2026-01-02T03:04:05Z"}
{"type":"view_deleted","view_id":"01J...","table_id":"01J...","version":7,
 "actor_id":"01J...","at":"2026-01-02T03:04:05Z"}
```

- `config` 永远是**整份**配置（字段列表、筛选、排序、分组、行高、类型专属小节与表单小节），
  不是增量；客户端收到后整体替换本地副本。
- 只有**提交成功**的写入广播：版本不匹配的 PATCH 返回 409 `view.version_conflict`，不广播；
  广播只发成功提交后的最新配置。
- `view_deleted` 的 `version` 是删除前的最后版本（删除本身不递增版本）。
- 帧在事务提交后发出；发布失败只记服务端告警、不回滚写入——帧是提示，快照才是事实。
- **扇出在提交之后异步进行**：写请求只把变更入队就返回，帧由单 drainer 按提交顺序交付给
  过滤后的订阅者。因此一次配置写的延迟与订阅者数解耦，帧的到达可能比 HTTP 响应晚几毫秒；
  待办上限 256，积压时新帧被丢弃并计数（帧可丢，客户端用快照对齐）。

### 可见性过滤

帧只投递给**对该视图有 `view:read` 且能看见该视图**的订阅者（spec D2.9）：

- 判定 = `view:read`（应用/表/视图绑定继承）+ 可见性（`public` 对所有能读该表视图的人、
  `personal` 仅创建者、`restricted` 创建者与白名单用户/组成员）。
- 过滤依据是**提交时捕获的可见性快照**（可见性、创建者、白名单），不是投递时重新读视图行：
  因此 `view_deleted` 在视图行软删之后仍能正确过滤。
- 组白名单按投递时的组成员判定：被移出组的人不再收到该视图的后续帧；新加入组的人从下一帧起收到。
- 对某视图无 `view:read` 的订阅者**不会**收到它的任何帧，但同表其它视图与记录帧不受影响。

### 补齐语义：快照一致

**服务端不做视图事件重放。** `resume`/`snapshot` 只覆盖记录，视图帧不在其中；客户端断线重连后：

1. 建连拿到 `hello`（`seq` 只用于记录补齐）；
2. 对本地持有的每个视图 `GET /v1/views/{id}`，用返回的 `config` 与 `version` **覆盖**本地配置；
3. 在线态收到 `view_op` 时按 `version` 收敛：比本地大则替换，相等可忽略，小于本地视为乱序丢弃并
   触发一次快照拉取。

视图写入的版本总是服务端递增的，客户端不持有可写的版本，因此不存在「客户端版本补回」。

### 跨通道降级

视图配置引用其它通道的对象，被引用方消失时**取数不失败**（详见 `docs/views.md`）：

- 引用已删字段 → `GET /v1/views/{id}/records` 的 `warnings[]` 报 `view.field_deleted` /
  `view.config_degraded`，对应配置小节被忽略；
- `restricted` 视图的白名单主体被删除 → 视图退化为「创建者 + 仍存在的主体」可见，
  取数 `warnings[]` 报 `view.subject_deleted`（`field` 是被删主体的 id），不会因为白名单
  空掉而变成 public。

消费侧**不得**假设视图帧会补回这些降级：帧只是提示，降级由取数声明。

## 序号、补齐与快照

视图配置不参与本节：视图帧没有表序号，也不在 `resume`/`snapshot` 里（见「视图配置通道」）。

- 每张表的序号单调递增、无空洞；服务端按序号顺序向同表订阅者投递（并发提交造成的乱序在广播侧重排，
  缺口会等待最多 1s，超时按最小待发序号继续并告警）。客户端发现空洞应主动 `resume`。
- `resume{since}`：保留窗口 = `collab.resume_max_ops`（默认 10000 条）与 `collab.retention_hours`
  （默认 168 小时）取先到者。窗口内从 `since+1` 起分块返回 `ops`（每块 ≤ 500 条，`has_more` 指示是否还有），
  服务端会连续把窗口内的块发完。
- 窗口外：先发 `snapshot_required{since, oldest_seq}`，再发分块 `snapshot`（每块
  `collab.snapshot_chunk_records` 条，默认 1000，且不超过单页上限 1000）。快照在 `REPEATABLE READ` 只读事务内
  先取表序号再分页取行，序号与行来自同一快照；只包含**当前会话**可读的行与字段。分块受连接队列约束，
  队列不足时按背压规则关闭连接，由客户端重连。
- `since` 超前于当前表序号属于客户端错误：返回 `error{code:validation.invalid}`，连接保持。

## 在线状态、光标与心跳

- `presence`：服务端每秒聚合一次，仅在变化时向同表订阅者广播；按用户合并，离线（断开）后下一次聚合移除，
  不需要显式 leave。不落库、不进审计、不进入序号。
- `cursor`：每连接每秒最多 10 条，且同一单元格 100ms 内只转发一次给同表其它订阅者；不落库、不进审计。
- 心跳：服务端每 20s 发 WebSocket ping；60s 未收到任何帧（含 pong）判定离线，关闭连接并清理在线状态，
  不写审计。

## 关闭码

| 码 | 含义 |
|---|---|
| 1000 | 正常关闭（客户端主动断开） |
| 1001 | 服务端离开：优雅停机，或 60s 空闲超时（reason `idle.timeout`） |
| 1008 | 协议违规：入站速率超限（reason `limit.rate_exceeded`） |
| 1009 | 消息过大（reason `limit.message_bytes_exceeded`） |
| 1013 | 背压：发送队列超限（先发 `error{collab.backpressure}`） |
| 4403 | 禁止：权限撤销（`perm.revoked`）、表被删除（`table.deleted`）、租户挂起（`tenant.suspended`） |

关闭前服务端会在能写的情况下先发一帧 `error{code,message}`，让客户端区分原因。

## 背压与限额

均取配置（握手/建连时读快照，修改后新连接生效）：

| 键 | 默认 | 行为 |
|---|---|---|
| `collab.message_bytes` | 65536 | 单条入站消息上限，超出 1009 关闭 |
| `collab.inbound_per_second` | 50 | 每连接入站令牌桶（突发为两倍），超出 1008 关闭 |
| `collab.queue_messages` | 256 | 每连接待发消息条数上限 |
| `collab.queue_bytes` | 1048576 | 每连接待发字节上限 |
| `collab.snapshot_chunk_records` | 1000 | 快照分块行数（上限 1000） |
| `collab.resume_max_ops` | 10000 | 增量保留条数 |
| `collab.retention_hours` | 168 | 增量保留时长（与条数取先到者） |
| `limit.collab_connections` | 500 | 单租户并发连接数，握手期 429 |

队列超限时先丢弃 `presence`/`cursor`/`view_op`/`view_deleted`（计数），记录业务帧不丢弃：仍无法入队则
关闭写连接（1013）并让客户端重连补齐；所有丢弃与断开计数进入告警来源 `collab.backpressure`。
视图帧可丢弃是因为它的补齐路径是快照（`GET /v1/views/{id}`），不是重放。

## 权限撤销

服务端订阅 `authz.changed` 与 `auth.changed`：对受影响租户（事件带 subjects 时按用户）重新判定每个会话的
表读权限；失效即以 4403 `perm.revoked` 关闭，之后不再收到该表广播。表被删除关闭原因 `table.deleted`，
租户挂起关闭原因 `tenant.suspended`。

重判**不在事件派发 goroutine 上做**：事件到达时只把受影响会话标记为待重判并入队，由 4 个重判 worker
在数据库上逐个判定（排队上限 1024）。队列满时会话仍是「已标记」状态，1 秒一次的 presence 扫描会重试，
因此撤销是**有上限的延迟**（最迟约一个扫描周期），不会被丢。客户端看到的关闭可能比事件晚几毫秒到 1 秒；
`perm.revoked` 到达之后的广播一律不再投递。

## 已知限制

- 单实例广播：多实例部署时跨实例不实时，需后续替换广播实现（Redis/NATS）。
- `merge_report` 不落库，重复投递的响应里没有它（首次结果的值、版本与序号仍可重放）；
  重复投递的 `op_applied` 也不再带 `text_update`（增量已按序号落账，重投不会重复追加）。
- 字段与表结构变更不做实时广播，客户端重连或重新拉取元数据后生效。
- 视图帧不保证送达（背压时丢弃）且不重放：客户端必须能在任意时刻用 `GET /v1/views/{id}` 对齐；
  服务端不保存视图事件日志。
- 字符级文本合并只对 `text` 字段生效；其他文本类字段仍走段落级合并或后写胜。
- 文本文档锁是进程内的（与广播同一约束）：多实例部署时同一单元格的两个 op 必须落在同一实例，
  否则会互相覆盖。
