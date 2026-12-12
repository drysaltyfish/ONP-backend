# 查询、筛选与分页（08）

本文说明 `internal/query` 的接口、编译规则与已知取舍，对应工单
`FEATURES.md` §10「记录与查询」（F-REC-002/006/007）。

## 端点

| 方法 | 路径 | 权限 | 说明 |
|---|---|---|---|
| GET | `/v1/tables/{id}/records` | `record:read` | 无筛选列表；`limit` + `offset` 或 `cursor`（二选一） |
| POST | `/v1/tables/{id}/records:query` | `record:read` | 筛选 DSL + 排序 + 分页 + `fields` |
| GET | `/v1/tables/{id}/records/{rid}` | `record:read` | 单条读取；`fields` 显式选字段 |
| POST | `/v1/tables/{id}/records:aggregate` | `record:read` | 聚合与分组（见「聚合与分组」）；`x-pagination: none` |
| GET | `/v1/tables/{id}/records:search` | `record:read` | 全表搜索（见「全表搜索」）；`x-pagination: none` |

响应外壳：

```json
{ "items": [Record...], "total": 123, "next_cursor": "v1...." }
```

分页有两个入口（`pagination.Offset` / `pagination.Keyset`），请求带哪个参数就走哪个：

- offset 模式（请求不带 `cursor`）返回 `total`；cursor 模式（带 `cursor`）不返回 `total`。
- `next_cursor` 在还有下一页时返回，两种模式都有；客户端据此从 offset 切到键集翻页。
- 同一请求同时给 `offset` 与 `cursor` 返回 422 `validation.invalid`（没有「游标优先」这种优先级）。
- 规格侧标注 `x-pagination: both`（`docs/api/openapi.yaml`）：只有确实支持两种形态的列表才这样标，
  见 FEATURES.md §5.4。
- 数字字段在 `data` 中是 JSON 字符串（07 的传输约定不变）。

## 错误码

- `validation.invalid`（422）：AST 形状/深度/节点数、`fields` 格式非法、排序方向非法、`offset`/`cursor` 同时出现、参数同时出现在查询串与请求体。
- `validation.operator_not_supported`（422）：算子不在该字段类型的白名单。
- `validation.aggregate_not_supported`（422）：字段类型不能参与聚合（lookup/formula、非数字字段的数值指标），或指标函数不在白名单。
- `validation.sort_not_supported`（422）：多选、复选框排序。
- `field.forbidden`（403）：字段不存在或不可读（筛选、排序、`fields` 一律同码，避免探测）。
- `limit.page_size_exceeded`（422）：超过 `limit.page_size` 或协议上限 1000。
- `resource.not_found`（404）：跨租户、已删除的表/记录、行谓词之外的记录。

## 筛选 DSL

AST 为 `and`/`or`/`not` 组合，叶子是 `{field, op, value}`；深度 ≤ 5、节点 ≤ 100；`and`/`or` 至少一个子节点，`not` 恰好一个；节点只允许声明一个逻辑键。

算子矩阵来自 `fieldtype` 注册表（`OperatorsByType`），另对创建人/更新人系统字段补 `has_member`（工单把人员系统字段归为人员算子）。

语义要点：

- 文本 `eq` 区分大小写；`contains`/`starts_with`/`ends_with` 不区分大小写，用 `position`/`left`/`right` 实现，`%` 与 `_` 天然是字面量。
- 数字按 `numeric` 比较，接受数字或数字字符串（请求体用 `json.Number` 解码，不经 float64）。
- 日期按规范文本比较；`between` 闭区间；date-time 字段上的纯日期边界按当天 00:00:00–23:59:59 展开。
- 单选/多选接受选项 ID 或名称，统一为 ID。
- 人员 `has_member` 同时覆盖单值字符串与数组两种存储形态。
- `is_empty` 覆盖键缺失、`null`、空串、空数组；`is_not_empty` 是补集。
- 比较算子对“键缺失/`null`”不匹配（SQL NULL 语义）；空串是值，照常参与比较。`NOT` 的子表达式在编译时 `COALESCE(..., false)`，使否定是真正的补集；`AND`/`OR` 不加包裹，从而保留索引可用的列表达式。
- **一处语义、两个 adapter**：算子“是否接受、如何判定、比较值如何规范化”只在
  `internal/records/predicate.go` 的语义表里写一次（`records.Resolve` /
  `records.NormalizeOperand` / `records.MatchCell`）。读路径的 SQL 编译器
  （`internal/query/predicate.go`）与写路径的进程内解释器各实现表里的 primitive，
  不各自维护算子分支；新增算子若复用已有 primitive，只改语义表一行与字段类型的算子矩阵。
  差分用例 `internal/query/predicate_parity_test.go` 按注册表的算子矩阵逐一比对两侧结果，
  漏实现或某侧更宽都会红。

编译输出是参数化 SQL 片段 + 参数数组：值永远走占位符；字段 ID 经 ULID 格式校验后作为 `data->'<id>'` 的 JSON 路径字面量出现（标识符只来自已校验的字段定义）。

行谓词来自 03 的 `Description.RowPredicate`，以 AND 叠加在调用方筛选之上；谓词引用不可读字段仍参与编译（否则范围会被放宽），谓词无法求值时按“无行命中”处理并记一条 warning（与写路径一致，宁可拒绝不放宽）。

行谓词编译成 SQL 的唯一入口是 `catalog.scopeClause`。ADR-0016 起同一编译器经 `Service.RowScopeClause` 导出为
`records.RowScopeCompiler` 端口（`records` 后置绑定，`Ready()` 缺绑定即启动失败），表级恢复用它在
`restoreRecordsOf` 的语句里把行集下推到 SQL。端口契约：

- 片段只作为 `WHERE` 的 AND 项使用；外层关系必须原样叫 `records`（lookup 片段用 `records.id` 关联，
  内层 `data` 指目标行别名 `t`）。
- 值只经参数传递；占位符从调用方传入的 `firstArg` 起编号，`Args` 顺序对应。
- `Restricts()` 为假 ⇒ 空片段（不加 AND 项），与列表查询一致。
- 谓词无法求值（未知字段、算子不适用、比较值非法）⇒ 编译成 `FALSE`，不是空片段、不是 500：
  空片段等于「放行所有行」。
- 差分口径：`predicate_parity_test.go` 的矩阵同样跑这个入口（SQL 片段选出的行与进程内解释器一致），
  另有与列表页同谓词、同字段目录的一致性用例。

空对象与 `nil` 同义：`records.RowPredicate.Restricts()` 为假表示“不设限”，**不是**“全放行”。授权层若要表达“没有可读角色”，必须自己拒绝这次读取，不能下发一个空谓词——读写两条路径都会把空谓词当成一条不存在的边界。

## 排序与分页

- 白名单：文本、电话、超链接、数字、日期、自动编号、创建/更新时间、单选、人员（多值取首个 ID）。多选与复选框返回 422 `validation.sort_not_supported`。
- 最多 3 键；未指定时 `created_at asc, id asc`；始终追加 `id asc` 作为稳定 tiebreak。
- `NULLS LAST` 恒定（与方向无关）；`asc`/`desc` 只影响主键值方向。
- 数字排序/比较使用 `(data->>'<id>')::numeric`，多值人员使用 `(data->'<id>'->>0)`。
- 排序字段无表达式索引时记 `record query sorts an unindexed field` warning（不静默慢查）。

游标：`v1.<base64url(payload)>.<base64url(HMAC-SHA256)>`，payload 为
`{v, t: 表ID, s: 表序号, o: 排序签名, k: 排序元组, i: 记录ID}`。

编解码统一由 `internal/platform/pagination.Codec` 提供（HMAC-SHA256，`v1` 前缀也参与签名，
不可降级）；query 只提供自己的载荷。同一个 Codec 也被 audit 列表使用，因此「游标只有一处
编码实现、密钥只有一处来源」（ADR 0007）。

- 篡改、跨表、跨排序、版本不符一律 422 `validation.invalid`（绝不当 500）。
- 游标不是快照：已提交的更新/删除可能让后续页少行，新写入可能出现在后续页；同一仍存在的记录不会重复。
- 密钥来自 `CURSOR_SECRET`，经 `Deps.CursorSecret` 注入；缺失或短于 32 字节时 `query.New` 返回错误，进程启动失败。

## 字段裁剪

字段集合 = 表活跃字段 ∩ 权限可读（09 再与视图可见集合取交集）。

- 响应构造层删除不可读字段，并把“确实有值才被删掉”的字段列入 `fields_omitted`（按字段 ID 排序）。
- `fields` 显式选择：格式非法 422；不存在或不可读统一 403 `field.forbidden`，且不返回任何部分数据。
- 09 传视图可见集合用 `Request.Mask`（宽松交集，不报错，也不放宽可读集合）。

## 可写性（can_write / fields_writable）

投影会在每条记录上填 `can_write` 与 `fields_writable`（ADR-0017）：前者是「主体持有 `record:update` 且该行
当前值命中合并行谓词」，后者是「主体可写字段 ID（升序，已排除服务端维护字段）」。判定在**投影之前**、用未裁剪
的存储值做：行谓词读到调用者不可读的字段时也要答对。盖章只有两处——`records.render`（单条读与写入响应）
与 `query` 的投影（`run` 与 `runSearch`）——所以列表、`:query`、视图取数、协同快照与搜索不会给出不同的可写性。

## 供 09/10 的接口

```go
// 09 视图取数：Mask 是视图可见字段集，Filter/Sort 来自视图配置。
Page(ctx, tableID string, req Request) (Page, error)

// 10 只读快照：在调用方 REPEATABLE READ 事务内读同一快照的表序号与一页行。
SnapshotPage(ctx, tx pgx.Tx, table data.Table, req Request) (Snapshot, error)
Snapshot(ctx, tx pgx.Tx, table data.Table) (int64, error)

type Request struct {
    Filter map[string]any; Sort []SortKey; Limit int; Offset *int; Cursor string
    Fields []string // 严格调用方选择（403 语义）
    Mask   []string // 宽松视图可见集合
}
type Page struct { Items []records.Record; Total *int; NextCursor string }
type Snapshot struct { TableID string; Seq int64; Items []records.Record; Total *int; NextCursor string }
```

`SnapshotPage` 只读：不写 `tables.seq`、不追加 `operations`、不改 `record_count`；分块与并发由 10 负责。

### 结果装饰器（11）

字段类型需要在响应里给出"读取形态"时（11 的 link 把存储 ID 变成 `{id,label,dangling}`），
用 `query.Deps.Decorator` 注入（生产装配直接给构造输入；`SetDecorator` 只保留给语句计数用例替换
querier）。搜索接缝 `query.Deps.Searcher` 同样是无环构造输入（票 08）。

```go
type ResultDecorator interface {
    Decorate(ctx, table data.Table, fields []data.Field, items []records.Record) error
}
```

- 在投影之后运行：只改写记录里**已经存在**的键，所以被裁掉的字段（字段权限或视图 mask）不会触发任何目标表查询。
- `Page`、`GetRecord`、`SnapshotPage` 三条读路径都会调用它；它不得改变返回哪些记录或字段。
- link 的实现按目标表分组，每个目标表两条语句（表状态 + 目标行），一页 1000 条引用不随页大小增长。

单条读取复用 07 的 `records.GetRecordInScope`（授权 + 行谓词 + 裁剪），08 只在其上应用 `fields` 选择。

## 索引策略

- `records_list_idx (table_id, created_at, id) WHERE deleted_at IS NULL`：默认列表顺序与游标顺序（迁移 0008）。
- 字段表达式索引（06 维护）现为 `(table_id, <表达式>) WHERE deleted_at IS NULL`，GIN 索引同样 partial：读取路径永远按表过滤活跃行，前缀列让筛选与排序直接走索引。
- 聚合分组索引（迁移 0012）：单值分组字段（单选、日期、复选框、人员、关联）多建一条 jsonb 表达式 btree
  `(table_id, (data->'<字段>')) WHERE deleted_at IS NULL`，让一维分组走上有序扫描而不是先全排后聚合。
  文本字段不建：单元格上限 10 万字符，超过 btree 条目上限，建索引会在写入时报错；文本分组按哈希聚合。
  多值字段（多选、多值人员、双向关联）按数组整体分组，已有的 GIN 索引服务成员筛选，本迁移不重复创建。
  迁移按 `fields` 里已存在的字段建索引；之后新建的字段由 06 的字段索引生命周期负责。
- 数字/日期之外的文本包含/前缀/后缀匹配在 M1 无索引，属预期。

## 性能

嵌入式 PostgreSQL、10 万行单表（`internal/query/bench_test.go` 的 helper 直接批量写入）：

| 场景 | p95 |
|---|---|
| 列表（无筛选，含 total） | ~24 ms |
| 3 层筛选 + 数字排序（含 total） | ~22 ms |
| 游标页（无 total） | ~2 ms |

`go test ./internal/query -run TestRecordQuery100kP95 -v` 输出实测值；`-bench` 可跑 `BenchmarkRecordList100k`、`BenchmarkRecordQueryNested`、`BenchmarkCursorPage`。

已知边界：筛选命中全表绝大多数行（例如数字区间覆盖 89%）时，`total` 与排序都退化为顺序扫描（实测 ~230 ms）；这类查询没有可用的选择性子集索引。需要时可按具体业务组合补复合索引，性能在工单 12 复测。

## 接线（root 负责）

```go
querySvc, err := query.New(query.Deps{
    Pool: pool, Log: log, Config: cfgSvc.Limits(), Records: recordsSvc,
    CursorSecret: cfg.CursorSecret,
})
if err != nil { return err }
// mount: querySvc.Mount(v1)（GET /tables/{id}/records、POST :query、GET /records/{rid}）
```

`Records` 只需要 `ReadScope`、`GetRecordInScope`，`*records.Service` 已实现。

## 已知限制

- 游标不提供快照隔离（按规格）。
- 自动编号排序按数值，但其索引是文本形态，排序不会命中索引（索引由 06 的类型策略决定）。
- 值以 `json.Number` 解码；超过 15 位有效数字的十进制输入仍由 `CanonicalDecimal` 精确处理，但客户端若先转 float64 会失真。
- 行谓词引用已删除字段时视为不可求值 → 返回空页并记 warning。
## 聚合与分组（03）

`POST /v1/tables/{id}/records:aggregate`（`x-pagination: none`）在同一个读管道里编译分组与指标，
行谓词与字段可读性照旧生效。

```json
{
  "filter": { "field": "<字段>", "op": "eq", "value": "..." },
  "group_by": ["<字段>"],
  "metrics": [ { "fn": "count" }, { "field": "<数字字段>", "fn": "sum" } ]
}
```

```json
{
  "buckets": [ { "key": { "<字段>": "值" }, "metrics": { "count": 2, "sum:<字段>": 30 } } ],
  "truncated": false
}
```

- `metrics` 必填且非空；`fn` 白名单为 `count`/`sum`/`avg`/`min`/`max`，大小写不敏感。
- 指标键：不带字段的整表 `count` 为 `count`；带字段的指标为 `<fn>:<字段ID>`（同一个字段可以同时求和与求平均）。
- `sum`/`avg`/`min`/`max` 只允许数字字段；`count` 允许任意**存储**字段（对字段计数即跳过空值）。
- 指标结果：`count` 是整数；其余按精确 numeric 计算后以规范十进制**数字**返回（`12.5`，不是字符串），
  与 07 的「数字单元格存 JSON 字符串」不同——聚合值是计算结果，不参与写回。无值时为 `null`。
- `group_by` 最多 2 个字段，白名单为文本、单选、多选、日期、复选框、人员、关联；
  数字、自动编号、创建/更新人与 lookup/formula 返回 422 `validation.aggregate_not_supported`。
  白名单只有一个来源 `query.GroupableType`：聚合、分组取数排序与视图保存时的分组校验
  （F-VEW-003）都引用它，新增一种可分组类型只改这一处。
- 分组键取**存储值整体**：多选/多值人员/双向关联按数组分组，`[]` 与 `[a]` 是不同桶；
  键缺失或为 `null` 的行单独成桶，`key` 里该字段映射到 `null`。桶按分组键升序（jsonb 全序）、空值最后。
- 桶上限 1000：SQL 侧多取一行判定，超出返回前 1000 个桶并置 `truncated: true`，同时记一条
  `aggregate reached the bucket limit` warning（不静默截断）。
- 空表：无 `group_by` 时仍返回一个桶（整表 `count` 为 0）；有 `group_by` 时返回空数组。

### 安全锚点

- 行谓词与调用方 `filter` 由 `catalog.scopeClause` 编成同一段 `WHERE`（与列表查询同一注入点），
  因此聚合不可能统计到调用者看不到的行；谓词无法求值时按「无行命中」返回空桶并记 warning。
- 字段可读性在「取哪一列」阶段判定：`group_by`、`metrics[].field` 与 `filter` 引用不可读字段一律 403 `field.forbidden`。
- 未知字段与格式错误的字段 ID 是 422 `validation.invalid`（与不可读字段的 403 区分开）。

### 编译与 SQL 形状

字段 ID 经 ULID 校验后作为 `data->'<id>'` 的 JSON 路径字面量；一切取值（筛选、谓词、指标）都是参数。
语句形如：

```sql
SELECT (data->'<g1>'), (data->'<g2>'), count(*), (sum((data->>'<n>')::numeric))::text
  FROM records
 WHERE table_id = $1 AND tenant_id = $2 AND deleted_at IS NULL AND <filter> AND <row predicate>
 GROUP BY (data->'<g1>'), (data->'<g2>')
 ORDER BY (data->'<g1>') ASC NULLS LAST, (data->'<g2>') ASC NULLS LAST
 LIMIT 1001
```

`internal/query/aggregate_internal_test.go` 断言这段形状：`LIMIT` 是最后一个参数、分组表达式是字段字面量、
调用方值与谓词值各自占位（两个片段分别从 `$1` 编号，拼接前必须重编号）。

### 分组排序（GroupOrder，06 内部能力）

`query.Request.GroupOrder` 是**服务端派生**的排序维度，只由视图配置（`config.group`）产生，
**不出现在任何请求体/OpenAPI 里**，客户端无法传入：

- 编译：`catalog.withGroupOrder` 把每个维度编成 `(data->'<field_id>') ASC NULLS LAST` 并前插到
  `ORDER BY`，其后保持视图排序键的原方向与原相对顺序，记录 ID 仍是最后的稳定 tie-break。
  表达式与聚合桶序**完全相同**，因此分组视图的扁平 `items` 与 `groups` 顺序严格一致，
  并复用同一 `gidx_<table>_<field>` 表达式索引。
- 校验：字段必须是本表活跃字段（否则 422 `validation.invalid`）、调用者可读（否则 403
  `field.forbidden`）、类型可枚举（与 `group_by` 白名单一致，否则 422 `validation.invalid`）；
  维度数 ≤2、不重复。分组维度**不占** `Sort` 的 3 键上限。
- 分页：`GroupOrder` 只用于 offset 路径。携带 `cursor` 时返回 422
  `pagination.cursor_unsupported`（键集元组不携带分组维度），offset 页也不再交出 `next_cursor`。
- 调用方只有 `internal/views`（视图取数）；其他读路径不设置该字段。

### 性能

嵌入式 PostgreSQL、10 万行单表、单选 × 日期 2 维分组（730 个桶，`count` + `sum`）：

| 场景 | p95 |
|---|---|
| `BenchmarkAggregate100k` / `TestAggregate100kP95` | ~270 ms（目标 ≤ 400 ms） |

`go test ./internal/query -run TestAggregate100kP95 -v` 输出实测值；`-bench BenchmarkAggregate100k` 可重复测量。
## 全表搜索（17）

`GET /v1/tables/{id}/records:search?q=&fields=&limit=` 在同一个读管道里取数：
分词与索引由 `internal/search` 负责，SQL、投影、行谓词沿用本包的编译器与投影。

- `q` 必填，空白 → 422 `validation.search_query_empty`；`limit` 默认 20、上限 100（超出 422
  `limit.page_size_exceeded`）；没有 `offset`/`cursor`，响应没有 `total`。
- 响应 `{items, highlights, truncated}`；`items` 是同一套投影与字段裁剪后的记录，
  `highlights` 是 `record_id → field_id → 原文片段`（Go 侧生成，无 markup）。
- 缺省检索并返回调用者可读的文本类字段（`text`/`phone`/`url`）；显式 `fields` 与列表同义
  （同时限定检索与返回），含不可读/不存在字段 → 403 `field.forbidden`。
- 行谓词仍由 `catalog.scopeClause` 编进同一个 `WHERE`：命中集合来自 `record_search`
  的 GIN 索引，再与 `records` 内连接，谓词之外的记录不会返回。
- 查询词条过滤（单字虚词、疑问填充词）与单字召回策略见 `docs/search.md`。
- 索引模型版本不一致或重建未完成 → 409 `search.reindex_required`；重建端点见 `docs/search.md`。

SQL 形状（值全部参数化，字段 ID 只来自已校验的字段定义）：

```sql
SELECT <records 列>
  FROM records
  JOIN (SELECT DISTINCT record_id FROM record_search
         WHERE table_id = $1 AND field_id = ANY($3)
           AND to_tsvector('simple', tokens) @@ plainto_tsquery('simple', $4)) hit
    ON hit.record_id = records.id
 WHERE records.table_id = $1 AND records.tenant_id = $2 AND records.deleted_at IS NULL
   AND <row predicate>
 ORDER BY records.id
 LIMIT $5
```

`internal/query` 不写 `record_search`：索引由记录写路径（`internal/records` 的
`SearchIndex` 接缝）在同一事务内维护。

