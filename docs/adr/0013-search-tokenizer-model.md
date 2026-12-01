# 全表搜索用 gse 分词 + PostgreSQL simple tsvector，不依赖任何扩展

状态：已采纳（M2，工单 17）

## 上下文

M2 要求「用中文关键词搜索全表并看到高亮片段」「专有名词（如网协维枢）不被切碎且能命中」「疑问式查询（怎么申请报销）不会因分词被 AND 归零」。M1 里文本字段是 `IndexNone`，全表只能顺序扫。

PostgreSQL 自带的全文检索只有两类中文方案：装 `zhparser`/`pg_jieba` 扩展（引入部署依赖与版本面），或使用 `simple` 配置（不做词典切分，只能按空格/标点切）。后者对中文语句无效——整句被当成一个词条。业务词典（公司名、产品名）也必须可配置，否则专有名词一定会被切碎。

## 决定

1. **分词在 Go 侧做，索引在 PG 侧建。** 进程启动时用 `github.com/go-ego/gse`（纯 Go）构建一次分词器（`SkipSubSeg=true` 抑制子段切分，可用 `SEARCH_DICT_PATH` 加载业务词典），写入时把单元格切成词条、以空格连接存入 `record_search.tokens`，PG 侧用 `to_tsvector('simple', tokens)` 建表达式 GIN 索引：

```sql
CREATE INDEX record_search_tokens_gin ON record_search
  USING gin (to_tsvector('simple', tokens));
```

`to_tsvector(regconfig, text)` 是 immutable，因此可以直接建表达式索引；`tokens` 不含原始标点，空格是唯一分隔符，所以「gse 怎么切」与「PG 怎么切」在同一个空间里。

2. **查询走同一个分词器。** `GET /v1/tables/{table_id}/records:search?q=&fields=&limit=`（`limit` ≤100、默认 20、`x-pagination: none`）先把 `q` 用同一个分词器切词，再过一层**保守的**停用词/疑问词过滤（怎么、如何、请问……），然后 `plainto_tsquery('simple', <过滤后词条>)` 匹配索引。过滤后为空则直接返回空结果，**不构造空 tsquery**（PG 的空 tsquery 语义会变成匹配一切或报错，两者都不可接受）。
3. **高亮在 Go 侧生成。** 命中词条已知，`search` 包在渲染文本上定位并截取片段，响应 `highlights: {record_id: {field_id: [片段]}}`，不依赖 PG 的 `ts_headline`。
4. **索引维护与写入同事务。** 文本字段写入（单条/批量/导入/CRDT 渲染/恢复）在同一事务内更新 `record_search`；记录删除、字段删除同事务清理。搜索索引只从 `records.data` 的渲染文本单向派生，**不得**从 CRDT 状态回流。
5. **分词模型是可比较的字符串。** `search_model = "gse/<版本>+dict/<词典哈希>+rules/<规则版本>"` 存进 `configs`；启动自检发现存储值与当前分词器不一致时，后台触发全量重建；`POST /v1/admin/search:reindex`（`platform_admin`）可手动触发，重建幂等可重入、分批提交、进度进 Job 与告警。重建未完成时搜索返回 409 `search.reindex_required`，而不是给出「和查询不在同一分词空间」的结果。
6. **搜索复用读路径的授权。** 行谓词与字段裁剪走与记录列表相同的编译注入点：`fields` 缺省为调用者可读的文本字段，显式指定不可读字段返回 403 `field.forbidden`。

## Consequences

- 部署不引入任何 PG 扩展或 CGO：`gse` 是纯 Go，`simple` 是所有 PG 都带的配置，CI 与生产环境的差异面因此不变。
- 代价是内存：`gse` 词典常驻约 53–132 MiB（视词典大小），这条写进了 [部署文档](../deployment.md) 与容量规划；worker 数因此默认保守。
- 索引与查询必须使用同一分词模型，否则命中会因为切分差异而漂移；`search_model` + 启动自检 + reindex 端点把这种漂移变成可观测、可修复的状态，而不是随机漏检。
- 疑问句「不归零」是因为停用词过滤在 Go 侧完成（而不是把整句交给 PG 做 AND），并且查询是 OR 语义的词条集合；这符合「自然语言输入也要能召回」的产品要求，代价是召回可能变宽（最后仍受行谓词与字段裁剪约束）。
- 全量重建是有成本的（按租户、分批提交），因此 `POST /v1/admin/search:reindex` 是平台管理员动作并写审计 `search.reindex`；重建期间搜索 409 是这个决定最直接的可见代价。
- 已知限制：高亮片段在 Go 侧按词条定位，不做词形还原或同义扩展；搜索不覆盖非文本字段（数字/日期用筛选）。
