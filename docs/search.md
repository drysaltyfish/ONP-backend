# 全表搜索与 reindex（17）

本文说明 M2 的全表搜索：分词模型、`record_search` 索引的维护、查询语义、reindex 运维与
错误码。对应工单 `.scratch/m2-presentation/issues/17-search.md` 与规格 D7.2/D7.3。

代码落点：

| 关注点 | 位置 |
|---|---|
| 分词器、索引写入、模型版本、reindex 任务 | `internal/search` |
| 搜索端点、SQL、投影、行谓词、高亮组装 | `internal/query/search.go` |
| 索引维护钩子（写入事务内） | `internal/records/search_index.go` |
| 迁移 | `internal/platform/db/migrations/0018_record_search.sql` |
| 配置键 | `internal/configsvc/registry.go` 的 `search.model` |

## 端点

| 方法 | 路径 | 权限 | 分页 | 说明 |
|---|---|---|---|---|
| GET | `/v1/tables/{id}/records:search?q=&fields=&limit=` | `record:read` | none | `q` 必填；`limit` 默认 20、上限 100 |
| POST | `/v1/admin/search:reindex` | `platform_admin` | none | 202 + Job（`type=search_reindex`） |

响应（`x-pagination: none`：没有 `total`，也没有游标）：

```json
{
  "items": [Record],
  "highlights": { "<record_id>": { "<field_id>": ["…网协维枢报销流程…"] } },
  "truncated": false
}
```

- `items` 走与记录列表**同一套投影与字段裁剪**（`catalog.project`）：不可读字段既不参与匹配，
  也不会出现在 `data` 里（`fields_omitted` 与列表一致）。
- `highlights` 只在命中且可读的字段上出现；片段是原文子串，两端被截断时加 `…`，
  服务端不生成任何 markup（前端自行高亮）。
- `truncated` 表示命中数超过 `limit`；`limit` 不是分页，接口不提供翻页。
- 命中顺序按记录 ID 升序（ULID，即创建顺序），不按相关度打分：M2 不做排序调参。

## 分词模型

- 分词器是 `github.com/go-ego/gse`（纯 Go，内嵌词典），**进程启动构建一次、全局共享**：
  `search.Default()` 由 `app.Build` 调用，构建失败即启动失败。禁止按请求创建分词器。
- `SkipSubSeg=true` 必须在载入词典**之前**设置（只影响搜索模式的子词索引，省下约 40% 词典内存）。
- 可选业务词典：`SEARCH_DICT_PATH` 指向一个 gse 词典文件（`词 频率 词性` 每行一条）。
  文件在进程启动时读入，读失败或格式错误即启动失败；词典中的词在索引与查询两侧都保持整词，
  专有名词因此不会被切碎。
- 索引词条：`Tokenizer.Tokens` 用同一分词器切分，丢弃不含字母/数字的标点与空白 token，
  去重并保持首次出现顺序，以**单个空格连接**存入 `record_search.tokens`。
  单字段上限 4000 个词条 / 64 KiB，超出按词条边界截断（超长单元格不会把索引撑爆）。

### `search.model`

```
gse/<分词器版本>+dict/<词典哈希>+rules/<过滤规则版本>
```

- 词典哈希是业务词典文件内容的 SHA-256 前 16 个十六进制字符；未配置业务词典时为
  `embedded`（内嵌词典的变化由分词器版本覆盖）。
- `rules` 覆盖标点过滤、虚词表与疑问词表；改这些规则必须同步升级 `search.RulesVersion`。
- 值存放在 `configs`（scope=tenant，键 `search.model`），由 reindex 写入，
  可租户级覆盖、可版本化、可审计、随 `config.changed` 广播失效。
- 空值（没有配置行）表示「该租户从未需要重建」：迁移 0018 只为**已有记录**的租户写入
  `pending` 标记，新租户的记录在写入事务内即时入索引，因此一开始就是可搜索的。

## 索引维护

`record_search` 一行对应一个 `(表, 记录, 字段)`，只覆盖文本类字段（`text`/`phone`/`url`）。
GIN 表达式索引是唯一访问路径：

```sql
CREATE INDEX record_search_tokens_gin ON record_search
  USING gin (to_tsvector('simple', tokens));
```

维护点在**写事务内部**（`internal/records` 的 `SearchIndex` 接缝），失败即整体回滚：

| 写入路径 | 行为 |
|---|---|
| 单条/批量创建 | 事务内 upsert 该记录全部文本字段的词条 |
| 单条/批量更新 | 同上（按整条记录重算，字段被清空则删除该行） |
| 单元格写入（REST 与协同时通道 `ApplyCell`） | 同上 |
| CRDT 渲染文本 | 渲染结果写回 `records.data` 后由同一 `ApplyCell` 入索引；**绝不**从 `text_crdt` 回流 |
| 记录软删 | 同事务删除该记录所有索引行 |
| 记录恢复 | 同事务按恢复后的 `records.data` 重建 |
| 字段删除（数据模型钩子） | 同事务删除该字段的索引行 |
| 字段恢复（数据模型钩子） | 同事务按 `records.data` 重建该字段的索引行（按 ID 键集分页，每批 500 条） |

钩子通过 `search.ChainFieldDeleting`/`ChainFieldRestored` 与 02 的关联钩子共存，
装配期只追加一段（`internal/app/build.go`），不会覆盖别的切片的钩子。

## 查询语义

1. `q` 为空白 → 422 `validation.search_query_empty`。
2. 同一分词器切分 `q`，再过滤：
   - 单字虚词：`的`、`了`、`有`、`是`、`在`；
   - 疑问填充词：`哪些`、`怎么`、`为什么`、`如何`、`什么`、`哪`、`吗`、`呢`、`谁`、`多少`、`多久`。
   过滤后没有词条 → **200 空结果**（`items: []`、`highlights: {}`、`truncated: false`），
   不构造空 tsquery（空 tsquery 会命中所有行）。
3. 剩余词条以空格连接 → `plainto_tsquery('simple', $q)`，与
   `to_tsvector('simple', tokens)` 做 `@@`：**所有词条都要命中**（AND 语义）。
4. 命中集合由 GIN 索引给出（`SELECT DISTINCT record_id FROM record_search ...`），
   再与 `records` 内连接，行谓词与 `deleted_at IS NULL` 追加在同一 `WHERE` 上。
5. 行谓词复用 `catalog.scopeClause`（与列表、聚合同一注入点）：谓词无法求值时按
   「无行命中」返回空结果并记 warning，不放宽。

### 单字策略（已锁定）

**可召回**：不是虚词/疑问词的单字词条照常检索，索引保留单字词条，因此「枢」能召回
「网协维枢」。虚词/疑问词单字（如「的」）过滤后为空 → 200 空结果。
用例：`TestSearchKeepsTheSingleCharacterPolicy`。

### 字段集合与权限

- 缺省：调用者可读的文本类字段（`text`/`phone`/`url`）；它同时决定检索目标与返回字段（全字段）。
- 显式 `fields`：与列表的 `fields` 同义（同时限定检索目标与返回字段）。含不存在或不可读字段
  → 403 `field.forbidden`（整请求拒绝，与列表一致，避免探测）。
- 显式 `fields` 里的非文本字段不参与匹配（文本类之外没有索引词条），但仍按选择投影返回。
- 越权防线：匹配目标只由**可读文本字段**构成，所以命中不会泄露不可读值的存在；
  行谓词之外的记录即使命中也不返回。

### 高亮

Go 侧在原文里按词条定位（大小写不敏感，保留原始写法），每处命中取前后各 24 个字符，
每字段最多 3 个片段，重叠片段合并，被截断的一端加 `…`。
只用响应里已经投影好的单元格，因此高亮不会泄露被裁剪的字段。

## reindex 运维

### 何时需要重建

1. 分词器版本、业务词典或过滤规则变化 → `search.model` 与运行中的模型不一致；
2. 从 M1/旧库升级（迁移 0018 给已有记录的租户写入 `pending`）；
3. 重建失败留下的 `pending` 标记。

### 触发方式

- **手动**：`POST /v1/admin/search:reindex`（`platform_admin`），body
  `{"tenant_id": "<租户>"}`；平台管理员没有自带租户，必须显式指定。返回 202 + Job；
  未完成期间重复提交返回**同一个任务**（幂等）。
- **自动**：租户的首次搜索发现模型不一致 → 写 `pending` 之前先确保有一个重建任务，
  并返回 **409 `search.reindex_required`**（不返回半成品结果）。同一租户最多一个在跑的任务；
  自动入队有 60 秒冷却，避免坏索引把任务表刷满。
- **启动自检**：`app.Build` 调用 `search.Service.StartupCheck`，为每个存储模型与运行模型
  不一致的活跃租户入队一次重建（单次最多 100 个租户）。自检失败只记日志，不影响启动。
  说明：M2 采用「启动自检 + 首次搜索兜底」而不是阻塞启动的全量扫描；租户数很多时
  未入队的租户会在首次搜索时按自动路径入队。

### 重建过程

1. 写入 `search.model = "pending"`（配置写，走 configsvc：版本化 + 审计 + 广播失效）。
   从这一刻起该租户的搜索返回 409。
2. 遍历租户的活跃表。每张表先记下**版本水位**（表内 `max(updated_at)`），再清空自己的
   索引行，然后按记录 ID 键集分页（每批 500 条）从 `records.data` 重新切词写入。
   进度通过 Job `progress`/`phase` 上报（`indexing` 每页、`indexing <table_id>`
   每表、`verifying` 收尾）。
3. **水位重放**：走完后把 `updated_at >= 水位` 的行再按 ID 键集过一遍并重写索引。
   键集游标唯一覆盖不到的就是这一段——重建开始之后才可见、而 ID 又排在游标之前的
   记录（导入、回填写回历史 ID 都属于这一类）。
4. **收尾校验**：逐表统计「有可索引文本、却没有 `record_search` 行」的记录数。
   计数为 0 才写回 `search.model = <运行模型>`，并落 `search.reindex` 审计
   （租户、原因、模型、表数、记录数、missing=0）。
5. 失败：`pending` 保留（fail closed），记 error 级日志与告警 `search.reindex`
   （带 `missing` 条数），任务按 `job.fail` 终态；修复后重新触发即可。

### 与并发写入的隔离

重建期间**照常接受写入**（不锁表、不排队），并且不会用自己读到的旧值覆盖新写的词条：

- **批次读写同一个事务**：一个批次在同一个事务里读取记录、切词、写 `record_search`，
  并对读到的记录行持 `FOR SHARE`。因此并发写只有两种可能——先于本批读取提交（本批
  看到新值并索引它），或者等本批提交之后再写（它自己的词条后写生效）。批次还要先取
  `tables` 行锁（`FOR KEY SHARE`），与写路径 `LockTable` 的加锁顺序一致，避免
  「重建持记录锁等表锁、写路径持表锁等记录锁」的锁环。
- **水位重放**兜住键集游标的漏洞（上一步 3）。
- **收尾校验**兜住前两者都漏掉的情况：宁可保持 `pending`、让搜索继续 409，也不把
  缺行的索引宣告为就绪。

**自愈路径**：收尾校验失败时 `pending` 保留，任务失败并告警。修掉原因（例如补上
写索引的旁路写入、恢复时钟偏移的实例）后再次触发重建即可：那时该记录已在水位之前，
键集分页会正常索引它；自动路径（首次搜索 409 + 启动自检）也会按冷却窗口重试。
与 `link` 的每日对账不同，搜索没有后台对账任务——校验只发生在重建收尾，因此
「漏行」不会被自动发现，只会让那次重建失败并留下告警。

幂等与可重入：重建按事实源（`records.data`）重新派生，重复执行写出的行相同；中途被
租约回收或取消不留下「看起来已就绪」的状态。字段恢复钩子（`IndexField`）同样按 ID
键集分页（每批 500 条，`indexFieldBatch`），在调用方的 schema 事务里页读页写，内存
上界是一批而不是整列。

## 错误码

| 码 | HTTP | 场景 |
|---|---|---|
| `validation.search_query_empty` | 422 | `q` 缺失或全为空白 |
| `field.forbidden` | 403 | `fields` 含不存在或不可读字段 |
| `limit.page_size_exceeded` | 422 | `limit` > 100 |
| `search.reindex_required` | 409 | 存储模型与运行模型不一致，或重建未完成 |
| `scope.insufficient` | 403 | `POST /admin/search:reindex` 非平台管理员 |
| `resource.not_found` | 404 | 跨租户/不存在的表；重建请求里的租户不存在 |

## 性能

嵌入式 PostgreSQL、10 万行、单关键词（命中 1%，返回 20 条）：

| 场景 | p95 | 目标 |
|---|---|---|
| `TestSearch100kP95` / `BenchmarkSearch100k` | ~7 ms | ≤ 150 ms |

`ONP_PERF=1 go test ./internal/search -run TestSearch100kP95 -v` 复测；普通 `go test`
不跑墙钟断言（与 `internal/query` 的既有约定一致）。

### 重建的内存与耗时

重建按页读写（每页 500 条），内存上界与表行数无关：

| 场景 | 峰值堆增长 | 耗时 |
|---|---|---|
| `TestReindexMemoryFootprint/10000` | 59.3 MiB | 19.8 s |
| `TestReindexMemoryFootprint/100000` | 70.5 MiB | 2 m 47 s |

行数 ×10、峰值内存 ×1.19：不随行数线性增长（写入 20 万行索引的耗时仍是线性主导）。
`ONP_PERF=1 go test ./internal/search -run TestReindexMemoryFootprint -v` 复测；该用例
只记录峰值，不做墙钟或内存断言。

水位重放按 `updated_at >= 水位` 比较：如果表里最新的 `updated_at` 被一批行共用
（一次批量 INSERT 或测试里的固定时钟），这些行会被再走一遍，重建耗时约为两倍；
生产上按行分散的写入只会重放最后几行。

## 已知限制

- 命中不按相关度排序（按记录 ID/创建顺序），也不做同义词、拼音、模糊匹配；
- 业务词典只在进程启动时加载，换词典需要重启（模型变化后自动/手动重建）；
- 单字虚词与疑问词是闭集，规则变更要升 `rules` 版本并重建；
- 超长文本按 4000 词条 / 64 KiB 截断，截断部分的词不可搜；
- 搜索没有游标；一次最多 100 条；
- M2 是单实例：任务在进程内去重，进程重启后可能再提交一次同租户的重建（重建幂等，无副作用）；
- 重建水位按应用写入的 `updated_at` 比较：跨实例时钟偏差很大时可能漏重放，此时收尾校验
  会保持 `pending` 并告警（fail closed），再次重建即自愈。
