# 记录写入、校验与序号（07）

本文说明 `internal/records` 的接口、写路径与已知取舍，对应工单
`FEATURES.md` §10「记录与查询」（F-REC-001/003/004/005/010、F-MDL-012）。

## 端点

| 方法 | 路径 | 权限 | 说明 |
|---|---|---|---|
| POST | `/v1/tables/{id}/records` | `record:create` | 201，返回 `id`、`data`、`version=1` |
| PATCH | `/v1/tables/{id}/records/{rid}` | `record:update` | 必须带 `version`；只改提交的字段，`null` 清空 |
| DELETE | `/v1/tables/{id}/records/{rid}` | `record:delete` | 204；可选 `?version=` 做乐观锁；重复删除幂等 |
| POST | `/v1/tables/{id}/records/{rid}/restore` | `record:update` | 200；30 天内可恢复，版本连续 |
| POST | `/v1/tables/{id}/records:batchCreate` | `record:create` | ≤ `limit.batch_size`，单事务全或无 |
| POST | `/v1/tables/{id}/records:batchUpdate` | `record:update` | 每条独立校验版本 |
| POST | `/v1/tables/{id}/records:batchDelete` | `record:delete` | 重复 ID 去重 |
| POST | `/v1/tables/{id}/records:validate` | `record:create` | 干跑，不落库、不占序号、不写操作与审计 |

带 `Idempotency-Key` 的创建、更新、批量与删除在业务事务内调用
`idempotency.CompleteInTx`，提交后崩溃不会重复执行；回放返回首次响应且不重复分配版本与序号。

读取（列表、详情、查询）属于 08；本工单提供 `Service.GetRecord` 供其复用，已按字段读权限裁剪并返回
`fields_omitted`。

## 错误码

- `validation.invalid`（422）：`details.fields[]` 逐字段说明；未知字段也走这里。
- `field.readonly`（422）：客户端写创建/更新时间与人员、自动编号；`details.fields` 为字段 ID。
- `field.forbidden`（403）：字段写权限拒绝；`details.fields` 为被拒字段。
- `perm.row_forbidden`（403）：记录落在可写行谓词之外（创建按新值判定，更新按合并后的值判定）。
- `record.version_conflict`（409）：`details.version`、`details.current_version`、`details.current`
  （当前 `data`、版本与更新时间）。
- `validation.duplicate_value`（409）：`details.field` 与 `details.record_ids`。
- `limit.record_count_exceeded`（409）：`details.current`/`details.limit`。
- `limit.batch_size_exceeded`（422）：`details.current`/`details.limit`。
- 批量失败复用上述 code，并附 `details.index`（0 起，指向首条失败）与 `details.errors[]`。
- 跨租户、已删除的表或记录、超期恢复：`resource.not_found`（404）。

## 可写性下发（can_write / fields_writable）

读接口不只下发「可读」信息，也下发「可写」信息，前端因此能在编辑前区分**可写 / 行只读 / 字段只读 / 无权限**
四种状态，不必乐观编辑再撞 403（ADR-0017）：

```json
{"id": "01J...", "data": {"...": "..."}, "version": 3,
 "can_write": true, "fields_writable": ["<field_id>", "<field_id>"]}
```

- `can_write`：主体持有 `record:update` **且**该行当前值命中合并后的行谓词。按行数据判定，所以读接口能算；
  它不预告「改谓词引用字段后出界」的 403（那是写入按合并值判定的结果）。
- `fields_writable`：主体可写的字段 ID（升序），与写路径的接受集合相同——服务端维护字段（自动编号、创建时间、
  创建人、更新时间、更新人）从不出现，写它们仍是 422 `field.readonly`。它与 `can_write` 是**两根独立的轴**：
  能建不能改的主体（有 `record:create`、没有 `record:update`）会看到非空集合而 `can_write=false`；
  前端按 `can_write && 集合包含该字段` 判定单元格可编辑。
- 两者总是下发：`can_write` 永远是布尔（不是 `omitempty`），`fields_writable` 永远是数组（空数组而非 null）。
  openapi 按本票要求只增 `properties`、不收紧 `required`，所以这是实现保证而不是 schema 强制。
- 覆盖范围：`records.render`（单条读、写入/批量/恢复响应）与 `query` 的投影（列表、`:query`、视图取数、
  协同快照、全表搜索）两处盖章，规则同源；聚合、历史、导出不返回 `Record`，不带这两项。
- 语义边界：读与写共用同一份合并谓词，所以**出现在列表里的行当前必然行可写**；`can_write=false` 只来自
  「没有 `record:update`」（写入失败点是 403 `perm.denied`）。行被另一个主体移出谓词后，下一次读直接 404。
- 缓存：不做服务端缓存。行级判定依赖该行当前值，随每次写入变化；字段级只依赖（主体、字段定义），但
  `Description` 已按授权纪元缓存（ADR-0003），不再叠一层。响应无 `ETag`/`Cache-Control`。
- 成本：进程内谓词求值，单页 O(行数 × 谓词节点)，无额外 SQL 往返；单页上限 1,000、谓词深度 ≤ 5。

## 写路径

所有写入（REST 与协同）走同一条事务，顺序固定：

1. `data.LockTable` 锁表行，同时校验表与应用活跃、租户匹配；
2. `limit.record_count` 按表内活跃计数在本事务内判定；
3. 逐字段校验与归一化（06 的类型注册表 + `limit.text_length` + 人员租户归属）；
4. 唯一值：删旧行、插新行，冲突由 `record_unique_values` 主键裁决；
5. 行级写范围；
6. 改 `data`、版本加一、调整 `record_count`；
7. 一次 `UPDATE tables SET seq = seq + n, record_count = record_count + d` 分配连续序号；
8. 逐单元格追加 `operations`（`broadcast_status='pending'`）；
9. 追加审计（`record.create/update/delete/restore`）；
10. 事务内完成幂等记录；提交；
11. 提交后广播，成功标 `broadcast`，失败标 `failed` 并告警——失败不回滚写入。

授权、字段权限与行谓词在事务开启前解析：事务已占用一个连接等待表行锁，再从池里取第二个连接会造成
并发写入下的连接池死锁。

审计写入失败会回滚整个业务事务（沿用 05/06 规则）。

### 一个写入函数，四种 mode（M2-08 收敛）

创建、更新、逐单元格写入与恢复是**同一个函数** `writeSession.apply` 的四种 mode。它们共用同一批步骤，
顺序固定：单元格幂等（事务内）→ 目标记录与版本 → 归一化与必填 → 变更集合 → 数据库字段值 → 关系派生 →
行谓词 → 唯一值 → 行写入与派生索引 → 每个变更单元格一条 `operations` 与一条审计。mode 只决定五件事：

| mode | 版本检查 | 行谓词求值点 | 落 `operations` | 写审计 | 只算 diff |
|---|---|---|---|---|---|
| `ModeStrict`（创建） | 无 | 关系派生之后 | 是 | 是（批量写由调用方汇总） | 否 |
| `ModeLWW`（更新 / 逐单元格） | 乐观锁；单元格 lww 只报告覆盖 | 关系派生之后 | 是 | 是 | 否 |
| `ModeReplay`（恢复） | 无（由目标点与历史完整性决定） | 关系派生之后 | 是（`suppressed`） | 是（`history.restore`） | 否 |
| `ModePreview`（干跑） | 无 | 关系派生之后 | 否 | 否 | 是 |

调用方只需要知道「我是哪种写入」：它不再需要知道这个入口会不会写 `operations`、行谓词在关系派生
之前还是之后、干跑和真写差在哪。`writeRecord` 返回的结果里带新的 version、真正变了的字段以及它们原来的值，
干跑报的就是真写会做的那份 diff（批量干跑 `BulkValidate` 与 `POST .../records:validate` 因此与真实写入同一判定，含 `limit.record_count`）。资源上限类错误不走 200-envelope：它们按真写的 typed 错误原样返回（例如 `409 limit.record_count_exceeded`），只有字段级校验问题进 200 的 `errors[]`。
删除与「撤销删除」是记录生命周期转换，不是单元格写入，留在 `deleteOne` / `restoreOne`。

### 干跑与真写的差异

干跑（`ModePreview`）与真写共用同一条 `apply`，所以字段校验、必填、唯一值、行谓词与
`limit.record_count` 的判定一致。差的是**只有真写才存在的事实**：

| 事实 | 真写 | 干跑 |
|---|---|---|
| 关系派生值 | 事务内先维护边表 `record_links`，再从边表派生并替换提交值 | 不派生：干跑不写边表，派生值无从得到 |
| 自动编号 | 事务内按批预留连续块 | 不分配 |
| 序号 | 事务内一次分配 | 不占用 |

不派生是刻意的：关系值是边表的缓存，边表才是真值来源，干跑一旦写边表就不再是干跑。这条缺口
在响应里如实报出，而不是让 `valid` 读起来像「已经全部检查过」：

- `POST /v1/tables/{id}/records:validate` 的 200 body 固定带 `warnings[]`：没有未覆盖项时是空数组，
  所以客户端对每张表读同一个形状。
- 表含关系字段（`link` / `duplexLink`）时给一条 `warning.relation_values_not_previewed`，说明
  「派生关系值不预览」。它与导入报告的 `warning.duplicate_header` 是同一个 `warnings[]` 概念：
  只陈述覆盖范围，不改变 `valid`，也不是错误条目；被拒的记录同样带这条 warning。
- 由此**派生值相关的约束不在干跑覆盖范围内**：行谓词读关系单元格时，干跑读提交值、真写读派生值；
  任何以派生结果为准的判定（例如按关系字段收窄的行级可见性）只有真写能给出最终答案。
  干跑说「可创建」指的是真写会接受这条输入，不是「派生之后仍然通过」。
- 批量干跑（`BulkValidate`，导入预检）走同一个 `ModePreview`，因此同样不派生；它的报告是
  已检查/无效计数，没有逐行的 `warnings[]` 通道。

## 序号与自动编号

- `tables.seq` 与 `operations.seq` 单调递增，事务内一次分配，不逐条更新同一行。
- 自动编号在插入记录前按批预留连续块；删除记录不回收，**回滚允许产生空洞**（事务回滚会归还计数器，
  但并发回滚与部分失败仍可能留下未使用的编号），客户端不得把自动编号当作连续计数。
- 更新只在确有变化时递增版本；提交了相同值不产生操作、不递增版本、不写审计。
- 单元格写入（`ApplyCell`）总是产生一条操作，便于协同确认按序号对齐。

## 供 08/09/10/11 的接口

```go
// 10 的唯一写入口；strict 版本不匹配 409，lww 覆盖并返回被覆盖前值、结果版本与新序号。
ApplyCell(ctx, ApplyCellRequest{TableID, RecordID, FieldID, BaseVersion, Value, ActorID, ClientOpID, Mode}) (ApplyCellResult, error)

// 10 的合并基线；历史不可得时 Found=false（降级为后写胜），不伪造空值。
FieldValueAtVersion(ctx, tableID, recordID, fieldID string, version int64) (FieldValue, error)

// 10 实现；records 在提交后调用，失败只标 failed + 告警。
type Publisher interface { Publish(ctx context.Context, events []Event) error }

// 08 的读取入口；已按读权限裁剪并填 fields_omitted。
GetRecord(ctx, tableID, recordID string) (Record, error)
```

- `Publisher` 默认 `NopPublisher`（丢弃事件但仍把操作标为 `broadcast`，使 pending 队列只表示
  “未尝试广播”）。
- `Event` 携带 `table_id/seq/kind/record_id/field_id/value/before/version/actor_id/client_op_id/overwritten`。
- 10 在 `ApplyCell` 里传 `ActorID`（连接已认证），records 用它解析该用户的授权与组。
- `client_op_id` 在 `(table_id, actor_id)` 下唯一；重复投递直接返回首次结果，不分配版本与序号。
- 11 的关联字段校验钩子：字段值先经 06 的注册表归一化（11 注册 `link` 后自动生效），再交给可注入的
  `records.FieldValueValidator` 做数据库校验。见下节。

## 接线（root 负责）

```go
// 无环接缝（关系维护、任务框架、搜索索引）是构造输入：缺一个就是构造错误，
// 不会静默降级成「关系值不派生」「表级恢复 500」「索引不维护」（票 08）。
recordsSvc, err := records.New(records.Deps{
    Pool: pool, Clock: clk, IDs: ids, Audit: auditSvc, Alert: auditSvc, Log: log,
    Policy: policySvc, Config: cfgSvc, Tables: dataSvc, Registry: registry,
    Relations: relationMaintainer, Jobs: jobsSvc, Search: searchSvc,
})
if err != nil {
    return err
}
collabSvc := collab.New(collab.Deps{
    Pool: pool, Log: log, Clock: clk, IDs: ids, Config: cfgSvc,
    Tables: dataSvc, Record: recordsSvc, Query: querySvc,
    Auth: ident.Authenticator(), Alert: auditSvc,
})
recordsSvc.BindPublisher(collabSvc) // 真环：collab 依赖 records，构造后再绑
if err := recordsSvc.Ready(); err != nil {
    return err // 漏绑 publisher / field validator 是启动失败，不是首写降级
}
// mount: recordsSvc.Mount(v1); collabSvc.Mount(v1)
// PublicPaths 需放行 GET /v1/collab（握手自己认证，失败一律 403 不升级）
// 停机顺序：先 collabSvc.Close()（1001 关闭会话），再 srv.Shutdown(ctx)。

M1 的协同广播是**进程内单实例**实现：多实例部署时，同一表连接不同实例的两个客户端只有通过
`resume` 才能看到对方实例写入的增量；跨实例实时广播需要替换 Publisher 实现（Redis/NATS），
见 docs/api/collab-protocol.md。
```

`Tables` 只需要 `LockTable`、`FieldsForTable`、`Field` 三个方法，`*data.Service` 已实现。

## 数据库后端字段值校验（11）

字段类型注册表只能做不查库的归一化；需要查库的值校验走一个独立的、可注入的接缝：

```go
// Prepare 在写事务外运行（解析目标表授权要用连接池）；Validate 在写事务内运行，只拿事务句柄。
type FieldValueValidator interface {
    Prepare(ctx, table data.Table, fields []data.Field) (FieldValueCheck, error)
}
type FieldValueCheck interface {
    Validate(ctx, q data.Querier, tenantID, tableID string, values map[string]any) error
}
```

- 安装：`recordsSvc.BindFieldValidator(link.NewValueValidator(link.Deps{Registry: registry, Targets: recordsSvc}))`。
  link 反向 import records，所以这是后置绑定；`records.Ready()` 在装配末尾校验它（票 08）。
- 调用点：`createOne`（全部提交值）、`updateOne`（只校验真正变化的字段，回传悬空原值不失败）、
  `applyCell`（协同单元格写入）、`ValidateWrite`（干跑，用连接池）。都在同一事务内，返回错误即整条/整批回滚。
- 两阶段的原因是 07 的既有约束：写事务持有表行锁，事务内再借连接池会死锁；授权解析必须在事务外完成。
- 表没有该类型字段时 `Prepare` 返回 `nil`，无关写入零开销。

## 变更历史与保留（M2-04）

### 端点

| 方法 | 路径 | 权限 | 分页 | 参数 |
|---|---|---|---|---|
| GET | `/v1/records/{rid}/history` | `record:read` | `none` | `from`、`to`、`actor_id`、`limit` |
| GET | `/v1/tables/{id}/history` | `record:read` | `offset` | `from`、`to`、`actor_id`、`record_id`、`limit`、`offset` |

`from`/`to` 是 RFC 3339 时间戳，闭区间；`limit` 记录级默认 100、上限 1000（超限
`limit.page_size_exceeded`），表级走 `pagination.Offset`（带 `cursor` 返回 422
`pagination.cursor_unsupported`）。

响应：

```json
{
  "items": [
    {"seq": 12, "record_id": "01J...", "field_id": "01J...", "actor_id": "01J...",
     "kind": "cell_write", "before": "旧值", "after": "新值",
     "request_id": "req-01J...", "at": "2025-05-01T09:00:00Z"}
  ],
  "total": 3,
  "fields_omitted": ["01J..."]
}
```

- 表级历史报 `total`，记录级历史只报 `items`（`x-pagination: none`）。
- `fields_omitted` 只在确有字段被裁剪时出现；条目整体省略，旧值与新值都不会下发。
- 记录级事件（`record_deleted`、`record_restored`）没有 `field_id`，因此不会被字段裁剪丢弃；
  软删记录的记录级历史仍可读（删除不是读取权限的终点，行谓词仍然生效）。

### 语义

- 事实源就是 `operations`；一次写入的多条操作共享 `request_id`，**不折叠**，逐条返回。
- 排序固定为 `created_at DESC, seq DESC`（序号做次序键，页边界不重不漏），`at` 一律 UTC。
- 行谓词与字段裁剪和记录读路径同源：表级历史把行谓词按 `records` 解释后收窄 `record_id` 集合，
  记录级历史对目标记录判定谓词，越权一律 404（不泄露存在性）。
- 保留窗口是**策略**而不只是清理计划：早于 `history.retention_days`（默认 180，租户可覆盖）的操作
  即使尚未被清理也不返回；`from` 早于窗口时夹到窗口下界（不报错），窗口外条目不会出现在任何一页。
- `Service.HistoryWindow(ctx, tableID)` 回答「最早可恢复点」（`earliest_restorable_at` 与
  `earliest_restorable_seq`）；`Service.RestorableAt(ctx, tableID, at)` 在目标早于窗口时返回
  422 `validation.history_unavailable`，`details` 带 `earliest_restorable_at`、
  `earliest_restorable_seq`、`retention_days`。恢复端点（08）直接复用这两处，不再自己算窗口。

### 清理任务

`Service.PurgeOperations(ctx)` 由 `app.Run` 的每日循环调用（与软删数据清理并列）：

- 只删 `operations`，**不删审计**（审计有独立的 `audit.retention_days`）。
- 每个租户用自己的保留天数；按表分批（5000 条/批）删除，避免长事务压住写入侧追加。
- 删除前先统计候选并打点（`operations retention purge starting`，带 `tables`/`candidates`），
  删除后记结果；重复执行幂等。
- 清理边界即 `min(seq)`：协同补齐不再按时间窗口判断，见下。

### 补齐窗口（与保留窗口分开）

`collab.resume_max_ops`（默认 10,000）管断线补齐，`history.retention_days` 管操作保留，两者独立：

- `resume{since}` 的可补边界 = `max(min(seq), 当前 seq - resume_max_ops + 1)`；
  `since + 1` 落在边界之前才回 `snapshot_required`。
- `collab.retention_hours` 不再参与补齐判定（键保留，供旧部署读取，语义已废弃）。
- 「断线 1 万条 ≤1s」基准不回归：`BenchmarkResume10k` 仍是 20 个 500 条的块。

### 恢复（M2-08）

| 方法 | 路径 | 权限 | 响应 | 说明 |
|---|---|---|---|---|
| POST | `/v1/records/{rid}/history:restore` | `record:update` | `200` Record + `warnings` | 同步，单事务 |
| POST | `/v1/tables/{id}/history:restore` | `table:manage` | `202` Job（`type=table_restore`） | 异步，单事务 |

请求 `{to_seq? | to_time?, record_ids?}`：`to_seq` 与 `to_time` **二选一**（都给或都不给 → 422
`validation.invalid`），`record_ids` 只对表级恢复生效，用于收窄受影响记录。

**回放规则**（`rules` 与历史读取共用同一份 `operations`）：

1. 对每个字段取**目标点之前（含）最后一条 `cell_write` 的 `after`**：`to_seq` 用 `seq <= n`，
   `to_time` 用 `created_at <= t`。没有对应写入的字段，目标值为空——所以「恢复到记录创建前」=
   该记录所有单元格回到空。
2. 回放集合是「当前有值的字段」∪「回放有目标值的字段」：当前有值但目标为空也要清零，
   这正是「恢复到创建前」能成立的原因。
3. 只有与当前值不同的字段生成新 `cell_write`：`before`=当前值、`after`=目标值；
   `records.version` **继续递增一次**（一次恢复一个版本），历史里因此出现一条新的恢复写入。
4. 写入与普通写入同一条路径：字段可写性、行谓词、字段值校验、唯一值、关系派生、搜索索引全部复用；
   行谓词不匹配 → 403 `perm.row_forbidden`。
5. 不可恢复的字段**跳过并进 `warnings`**（`{code, record_id?, field_id, message}`）：
   `field.deleted`（字段已删除）、`field.readonly`（服务端维护字段）、`field.forbidden`（调用者不可写）、
   `field.required`（目标为空但字段必填）、`field.invalid`（历史值对当前字段定义不合法，例如改过类型或收紧上限）。
6. **逐单元格判定历史可回答性**（`history.incomplete`）：`operations` 只保留 `history.retention_days`（默认 180 天），
   清理任务按天删除过期行，所以重放前对每个要重放或要清零的单元格判「目标点及之前答不答得出来」（ADR-0016 决定 1）：
   回放读在该单元格返回了一条 ≤ 目标点的保留写入，**或**该记录的 `records.created_at` 不早于保留窗口下界
   （记录生在窗口内 ⇒ 它的每条写入都晚于创建时间，不可能被清理）。两条事实分别来自回放读与记录行，
   判据不再对 `operations` 做第二次分组扫描。
   - 不可回答的单元格**逐个跳过**并给一条带 `field_id` 的 `history.incomplete`；同一记录其余可回答的
     单元格照常重放（不再是「整条跳过」）。
   - 当前为空、目标不可回答的单元格不告警：它本来没有东西会被清掉。
   - 记录生在窗口内、目标点之前没有该单元格的写入 ⇒ 目标值为空 ⇒ **照常清零**（「恢复到创建前」依赖这条）。
   - 「没有保留的写入」不等于「目标值为空」：判不出来就跳过，不能静默清空。
   - 判据依赖一条写路径不变量：每条 `operations.created_at` 不早于其记录的 `records.created_at`
     （`TestOperationsAreNeverOlderThanTheirRecord` 断言）；所以夹具不能只把 operation 推老。
   - 目标点在窗口内不只是请求合法性：`restorePointOf` 的 422 保证 `T ≥ cutoff`，上面第二条才成立。
     告警形态是「每个不可回答的非空单元格一条」，`WarningTotal` 仍是真实计数，`warnings` 仍截断到 100 条。

**保留窗口**：目标早于 `history.retention_days` 或早于最早保留的 `seq` → 422
`validation.history_unavailable`，`details` 复用 04 的 `earliest_restorable_at`/`earliest_restorable_seq`/
`retention_days`。`to_seq` 超过表当前 `seq` → 422 `validation.invalid`。

**表级上限**：恢复会改动超过 10,000 条记录 → 422 `limit.restore_records_exceeded`
（`details.current`/`details.limit`）。计数在排队之前同步完成，被拒绝的请求不产生 Job。

**表级恢复的行集**：由调用者的行谓词在 SQL 里限定（ADR-0016 决定 2）：`records` 声明 `RowScopeCompiler` 端口，
`query` 的 `RowScopeClause` 用同一份谓词编译器产出 `WHERE` 片段，`restoreRecordsOf` 把它 AND 进自己的语句。
谓词外的行既不读也不改，10,000 上限也只数谓词内的记录；谓词无法求值时片段是 `FALSE`，恢复 0 条而不是全表。
单记录恢复、写时校验、评论、导入仍用进程内解释器（「行谓词语义」的两个 adapter 不变）。

**任务与广播**：表级恢复排队 `table_restore`，worker 在**单事务**内重放全部记录，进度按已重放记录数推进
（`progress` + `phase=restoring`）。事务从重放第一条记录之前就持有该表的行锁（`SELECT … FOR UPDATE`），
直到提交或回滚才释放，所以同一张表上的其它写事务（包括第二次恢复）在恢复期间排队。整段恢复是一个事务：
取消或任何失败都整体回滚，Job 终态分别是 `cancelled` 与 `failed`，库里看不到任何写入——`operations`、
`history.restore` 审计、`tables.seq` 与 `table_changed` 摘要帧都不存在，只剩任务行的终态与 `job.fail`/`job.cancel`
审计。因此 `progress` 只表示「重放走到第几条记录」，不表示「已提交多少」；没有分批，也就没有「已提交条数」。
记录级与表级恢复的 `operations` 都以 `broadcast_status=suppressed` 落库，提交后广播一条
`table_changed{reason:"restore", records_changed, seq_from, seq_to, actor_id, at}` 摘要帧（客户端据此刷新，
不逐条重放）；广播失败只记日志与告警，不回滚已提交的恢复。

**审计**：`history.restore` 与业务同事务写入；`resource_type=table`、`resource_id=<table_id>`，
`details` 里 `scope=record|table`、`record_id`（记录级）、`target_seq`/`target_time`、
`records_changed`/`fields_changed`（表级）、`fields`/`version`（记录级）。

**已知取舍**：受影响记录在排队时算一次、执行时再算一次（期间写入会让两次结果不同，执行侧以自己那次为准）；
`limit.restore_records` 目前是常量 10,000（规格固定值），尚未注册成租户可覆盖的配置键；
软删记录不参与表级恢复（删除是记录级事件，不是单元格历史）；
同一张表的两次并发恢复由表行锁串行化（而不是 `jobs.tenant_concurrency`）：第二个恢复在第一次提交或回滚之后
才进入事务，重放到同一点后以 `records_changed=0` 的 succeeded 结束，客户端把 0 当作「无需恢复」，不需要 409。

### 迁移与广播状态

- 迁移 `0013_history_retention.sql`：`operations` 增加 `(table_id, created_at DESC)`、
  `(record_id, created_at DESC)` 两个索引，`broadcast_status` 的 CHECK 增加 `suppressed`。
- `records.BroadcastSuppressed` 是批量写（导入、表级恢复）写入的广播状态常量：这些路径的逐条操作
  不进实时广播，提交后改发一条摘要帧（14/08 使用）。

### 已知代价

- 表级历史在调用者带行谓词时，需要先把该表的活跃记录过一遍进程内谓词解释器再收窄 `record_id`；
  无行谓词的调用者不付这个代价。查询编译器的 SQL 行谓词在 `internal/query`（records 不能反向依赖），
  因此这里复用写路径的同一解释器保证读写一致，代价是 scoped 调用者的表级历史为 O(表内记录数)。
- 记录级历史上限 1000 条，且不提供游标：要翻更早的记录级历史请用表级历史 + `record_id` 过滤。

## 已知限制

- 行谓词在进程内解释执行（08 拥有查询编译器）；无法求值的谓词（未知字段、未知算子）按“不匹配”处理，
  即拒绝写入而不是放宽范围。
- 只做写入侧字段权限拒绝；读侧裁剪由 08 完成，本工单的响应已按同一份 `Description` 裁剪。
- 干跑不模拟自动编号分配与序号占用，因此不报告“编号将是多少”。
- 批量审计按记录逐条写入（1000 条批量 = 1000 行审计），与“任何已提交写入都必须同时有操作与审计”一致。
- 恢复记录不重新校验 `limit.record_count`（工单未要求；06 的恢复路径会校验）。
- 广播标记在提交后的独立语句里完成；若该语句失败只记日志，操作停留在 `pending`，由管理端发现。
- 干跑（`ModePreview`，`BulkValidate` / `POST .../records:validate`）不派生关系值、也不分配自动编号：行谓词在干跑里
  读提交值、在真写里读派生值；谓词读自动编号时干跑按「尚未分配」处理。关系字段的这条缺口由
  `records:validate` 的 `warnings[]` 报出，见上文「干跑与真写的差异」。
- 删除与撤销删除（`deleteOne` / `restoreOne`）不是单元格写入，不经过 `writeRecord` 的四种 mode。
