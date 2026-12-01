# 数据模型（应用、数据表与字段）

本文说明 `internal/data` 与 `internal/fieldtype` 的接口、接线方式与已知取舍，对应工单
`FEATURES.md` §9「数据模型」（F-MDL-001…008）。

## 端点

| 方法 | 路径 | 权限 | 说明 |
|---|---|---|---|
| GET | `/v1/apps` | 可见性过滤 | 只返回调用者有权读取的活跃应用，`{items,total}` |
| POST | `/v1/apps` | `app.create_policy` | 事务内建应用、默认表、主字段、4 个系统字段、4 个系统角色、创建者 owner 绑定、审计 |
| GET | `/v1/apps/{id}` | `app:read` | 无权读取返回 404（不泄露存在性） |
| PATCH | `/v1/apps/{id}` | `app:manage` | 改名/描述，`description: null` 清空 |
| DELETE | `/v1/apps/{id}` | `app:manage` | 软删除，30 天内可恢复 |
| POST | `/v1/apps/{id}/restore` | `app:manage`（保留绑定） | 恢复前校验应用数限额 |
| GET | `/v1/apps/{id}/tables` | `app:read` | 活跃表列表 |
| POST | `/v1/apps/{id}/tables` | `table:create` 或 `table:manage` | 事务内建表、主字段、系统字段、初始字段与索引 |
| GET/PATCH/DELETE | `/v1/tables/{id}` | `table:read` / `table:manage` | 详情返回 `field_count`、`record_count`、`seq` |
| POST | `/v1/tables/{id}/restore` | `table:manage` | 恢复前校验表数限额 |
| GET | `/v1/tables/{id}/fields` | `table:read` | 按 `position` 排序 |
| POST | `/v1/tables/{id}/fields` | `table:manage` | 追加到末尾，建表达式索引，`field_count+1` |
| PATCH | `/v1/tables/{id}/fields/{fid}` | `table:manage` | 改名/描述/属性/选项/必填/唯一/类型转换 |
| DELETE | `/v1/tables/{id}/fields/{fid}` | `table:manage` | 归档定义与全部取值后移除 |
| POST | `/v1/tables/{id}/fields/{fid}/restore` | `table:manage` | 30 天内恢复定义与取值 |
| POST | `/v1/tables/{id}/fields/reorder` | `table:manage` | 必须提交全部活跃字段的完整排列 |

带 `Idempotency-Key` 的创建在业务事务内调用 `idempotency.CompleteInTx`；提交后崩溃不会重复执行。

## 错误码

- `validation.invalid`（422）：`details.fields[]` 逐字段说明，属性错误用 `property.<attr>` 与 `options[i].<attr>`。
- `app.name_conflict` / `table.name_conflict` / `field.name_conflict`（409）：大小写不敏感的活跃行唯一。
- `field.type_mismatch`（409）：白名单外转换、主字段类型限制、精度降低、datetime→date；`details.record_ids` 给出首批冲突记录（≤10）。
- `field.index_locked`（409）：删除/移动主字段。
- `field.readonly`（422）：通过字段接口创建系统字段，或修改系统字段类型/必填/唯一/属性。
- `validation.duplicate_value`（409）：开启唯一时已有重复值，`details.field` 与 `details.record_ids`。
- `limit.app_count_exceeded` / `limit.table_count_exceeded` / `limit.field_count_exceeded`（409）、`limit.option_count_exceeded`（422）：`details.current` 为被拒后的预期用量（与 `configsvc.Limits.CheckAdd` 一致），`details.limit` 为上限。
- 跨租户、无权读取应用、已删除或其父应用已删除的表/字段：`404 resource.not_found`。

## 字段类型注册表（`internal/fieldtype`）

`fieldtype.Default()` 返回进程级注册表，`Register` 可追加类型（11 注册 `link`）。每个
`Registration` 声明：属性 schema 与默认值、值归一化、可比较性与算子、索引策略、
可为主字段/唯一/必填、是否系统字段与是否服务端赋值、允许的转换目标。

对外可复用 API：

- `Types()` / `Lookup(t)` / `Exists(t)` / `Label(t)` / `Kind(t)`
- `ValidateProperty(t, raw)` → 规范化属性；错误为 `*ValidationError`（逐属性）
- `NormalizeValue(t, ValueContext{Property,Options}, raw)` → 规范值；错误为 `*ValueError`
- `Operators(t)` / `SupportsOperator(t, op)` / `Comparable(t)` / `OpSet`（08）
- `CanBePrimary` / `CanBeUnique` / `CanBeRequired` / `IsSystem` / `IsServerAssigned`
- `CanConvert(from,to)` / `ConvertValue(from, raw, to, ConvertContext)`
- `IndexKind(t)`：`btree_text` / `btree_number` / `btree_date` / `gin` / `none`

14 种 M1 基础类型：`text`、`number`、`single_select`、`multi_select`、`date`、`checkbox`、
`user`、`phone`、`url`、`auto_number`、`created_time`、`created_by`、`updated_time`、`updated_by`。

第 15 种类型 `link`（单向关联，工单 11）由 `internal/link` 通过同一个公开注册口追加，不在
`M1Types()` 里，也不由 `M1()` 注册：

```go
link.RegisterFieldType(fieldtype.Default()) // 或 link.Install()，组合期调用一次
```

因此 `fieldtype.Link` 常量在本包，而声明归属 `internal/link`；重复注册返回错误。link 的属性、
值形态、悬空语义与接线见 [link-field.md](link-field.md)。

值形态：数字为 JSON 字符串（去尾零、受精度与 min/max 约束）；日期为 `YYYY-MM-DD` 或 UTC
`YYYY-MM-DDTHH:MM:SSZ`；单选为选项 ID；多选为选项 ID 数组（去重）；人员为租户内用户 ID；
系统时间字段为 UTC RFC3339。

## 接线

`internal/app`（root 负责）：

```go
checkers := data.NewCheckers(pool)
policySvc := policy.New(policy.Deps{..., Fields: checkers, Resources: checkers})
dataSvc := data.New(data.Deps{
    Pool: pool, Clock: clk, IDs: ids, Audit: auditSvc, Log: log,
    Policy: policySvc, Config: cfgSvc,
    Hooks: data.Hooks{ /* 09/11，见下 */ },
})
// mount: dataSvc.Mount(v1)
// identity: identity.Deps{Apps: dataSvc}
// 定时任务: 每日调用 dataSvc.PurgeExpired(ctx)
// /admin/usage: configsvc.Deps{Usage: dataSvc} 或 cfgSvc 注入 dataSvc
```

- **07（记录写入）**：`Service.LockTable(ctx, q, tenantID, tableID)` 锁定表行并校验表与其应用活跃；
  `Service.FieldsForTable(ctx, q, tableID)` 取活跃字段；`Service.Field(...)` 取单个字段；
  `fieldtype.Default().NormalizeValue` 归一化值；`IsServerAssigned` 拒绝客户端写系统字段与自动编号；
  `data.CanonicalUniqueValue(registry, field, raw)` + `data.InsertUniqueValue` / `DeleteUniqueValue` /
  `DeleteUniqueValuesForRecord` 维护 `record_unique_values`（键为 `(table,field,value_hash)`，
  `value` 为规范化值、`value_hash` 由 `data.UniqueValueHash` 生成）。记录表的形状
  （`data`、`version`、`created_by` 等）已由 0006 迁移建立，07 只追加 `operations` 等。
- **08（查询）**：从注册表读算子与可比较性；字段元数据用 `FieldsForTable`。
- **09（视图）**：`Hooks.TableCreated` 在建表（含应用默认表）事务内创建默认表格视图；
  `Hooks.FieldsReordered` 在同一事务内重写视图字段顺序。
- **11（单向关联）**：`link.Install()` 注册 `link`（属性 `target_table_id`，算子
  `eq/neq/is_empty/is_not_empty`，索引 `btree_text`），`link.NewFieldValidator().Hooks()` 的
  `ValidateField` 校验目标表属于同一租户同一应用且活跃。`UpdateField` 只在**类型或属性变化时**调用该
  hook，因此目标表被删除后字段仍可改名、删除、恢复。详见 [link-field.md](link-field.md)。
- **/me 应用列表**：`data.Service` 实现 `identity.AppLister`（`AppsForUser(ctx, tenantID, userID) ([]any, error)`），
  root 把它注入 `identity.Deps.Apps`。组绑定通过请求上下文解析。

## 存储与取舍

- 名称唯一为大小写不敏感的部分唯一索引（`WHERE deleted_at IS NULL`），并发同名由数据库裁决。
- `tables.field_count` 只统计活跃的**用户字段**（主字段算一个，创建时间/创建人/更新时间/更新人不算）；
  `limit.field_count` 以此为口径。
- 表级 `seq`、`auto_number_seq`、`record_count` 由 06 建列，07 维护取值。
- 表达式索引名 `fidx_<tableID>_<fieldID>`（小写）。数字用 `(data->>'fid')::numeric` btree；
  单选/复选框/自动编号用文本 btree；人员/多选用 GIN `jsonb_path_ops`；文本/电话/超链接不建索引。
  日期用规范 UTC 文本 btree——`text::timestamptz` 不是 IMMUTABLE，无法直接进表达式索引，
  而规范 UTC 文本的字典序即时间序。
- 索引是性能优化：缺失时查询仍必须正确（08 以 seq scan 兜底）。
- 删除字段：先写 `deleted_fields`（定义副本）与 `deleted_field_values`（逐记录原值），
  再从 `records.data` 移除键、删定义与索引；恢复窗口 30 天，超期由 `PurgeExpired` 物理删除。
  恢复时若同名活跃字段已存在返回 409；恢复位置追加到末尾。
- 删除表/应用只标记 `deleted_at`；其下数据保留但不可访问（父应用被删时表与字段一律 404）。
  `PurgeExpired` 删除超过 30 天的应用（连带角色、绑定、表、字段、记录、唯一值）与表（连带记录等）。
- 系统字段（创建时间/创建人/更新时间/更新人）随表创建，不计入字段限额，结构不可变，只允许改名与描述；
  自动编号是管理员创建的用户字段，值是服务端分配（`IsServerAssigned`）。
- 必填只能用于可写值字段；唯一只用于文本、数字、日期、单选、电话、超链接，且主字段不可唯一。
- 类型转换白名单：文本↔单选/多选、单选/多选→文本、数字/日期/复选框→文本；同类型属性变更只允许
  数字精度提高、人员单选→多选，datetime 不可降级为 date。转换仍在**同一个事务**内全量校验，
  但按主键游标分批：每批 `limit.convert_batch`（默认 1,000）行读取、转换并回写，内存上界是
  批大小而不是整表；任一批失败、出现冲突或审计写入失败都整次回滚，字段类型与原值不变。失败返回
  409 `field.type_mismatch` 与 `details.record_ids`（≤10）。类型转换另有行数上限
  `limit.convert_rows`（默认 100,000）：超过时在第一批之前返回 422 `limit.convert_rows_exceeded`
  并提示改走异步任务，不会写一半。转换期间在事务内持有表级 advisory lock（`LockTable` 的行锁
  已是写路径的闸门，advisory lock 额外串行同表的两次转换），不与此期间的写入交错。
- 所有结构性写入在同一事务内写审计（`app.*`、`table.*`、`field.*`，含 `field.convert`、
  `field.reorder`）；回滚时审计一并消失。审计写入失败同样回滚业务事务（与 05 的全局规则一致）。
- **角色与绑定的应用归属（21）**：`roles.app_id` 与 `role_bindings.app_id` 是纯文本列——`0003_policy.sql`
  早于 `apps` 表（`0006_data.sql`），所以库里没有外键把一行绑到同租户的应用上。管理写入入口
  （建/改/删角色、建/删绑定）因此先做一次归属校验：`app_id` 必须是**调用者租户内、未软删除**的应用，
  否则 404 `resource.not_found`，且不落任何行。`tenant_admin` 作用域只省掉权限判定，不省掉这项校验；
  读取路径维持既有隔离口径（详情 404、列表空列表），因为它们的查询本来就带 `tenant_id`。
- 历史上的孤儿行（`app_id` 在本租户没有对应应用）由 `0019_app_scope_cleanup.sql` 清理：迁移先计数再删行，
  把数量累加进 `app_scope_cleanups`（`version`、`roles_removed`、`bindings_removed`、`cleaned_at`）并发
  `NOTICE`，可重复执行。`bindings_removed` 只含显式删除的绑定；`role_bindings.role_id` 上的
  `ON DELETE CASCADE` 随之删掉的绑定不计入（例如绑定的 `app_id` 仍有效、但 `role` 的 `app_id`
  已不存在的那类绑定）。外键与「启动期拒绝脏数据」留到下一轮（spec 决策 D11）。

## 基准与资源上限

`internal/data/benchmark_test.go` 提供 `BenchmarkCreateTable`、`BenchmarkCreateField` 与
`BenchmarkConvertFieldType`（默认播种 10k 行，`conversionRows` 常量可提到工单要求的 10 万行）：

```
go test ./internal/data/ -run '^$' \
  -bench 'BenchmarkCreateTable|BenchmarkCreateField|BenchmarkConvertFieldType' -benchtime 10x
```

参考值（Windows/16 核，embedded PostgreSQL）：建表约 4.7 ms、建字段约 3.2 ms、10k 行数字→文本转换
约 180 ms（≈55k 行/秒）——这是票 14 之前「整表读入再一次写回」实现的数字，仅作量级参考。票 14 起
转换按 `limit.convert_batch` 分批读写，内存上界约为「批大小 × 单值文本」而不是「该字段值文本总量 +
record ID 列表」，每批写一条 `field conversion batch` 进度日志（含已转换条数与总数），可用它核对
转换的分批；50k 行长文本的流式用例见 `internal/data/convert_streaming_test.go`。

