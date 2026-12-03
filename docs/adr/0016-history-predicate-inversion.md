# 表级恢复的完整判据收在单元格级，行谓词由 query 编译

状态：已采纳（M2 收尾，工单 20e；实现另票）

## 上下文

`POST /v1/tables/{id}/history:restore` 把一张表重放到过去的目标点。「重放到目标点」的答案是每个单元格在目标点上的值；
只有该单元格的历史仍然可读，这个答案才存在。[ADR-0012](0012-history-retention-and-restore.md) 决定 7 与
[ADR-0014](0014-strategy-and-enforcement-in-one-layer.md) 决定 4 已经把它写成硬规则：「没有保留的写入」不等于「目标点为空」，
判不出来就跳过。工单 08 落地的判据是 `internal/records/restore_store.go` 的两级检查：

- 记录级 `completeSince`：该记录最早一条仍保留的 `cell_write` 是否还在历史保留窗口内；
- 字段级 `covers`：某个当前非空的单元格是否至少有一条仍保留的写入。

两级都是**代理指标**：它们回答的不是「这个单元格在目标点上有没有答案」。两个方向都会错：

1. **过保守（能力缺口）。** 记录级判据只要有一条窗口外的写入就整条跳过，哪怕该记录每个需要回答的单元格都有窗口内的写入
   （两个字段，一个的写入在窗口外、另一个今天写过，只能整条跳过）。字段级判据只看「某处有写入」，不看「目标点之前有写入」。
2. **不够保守（危险方向）。** `covers` 不区分写入发生在目标点之前还是之后：一个单元格唯一的保留写入在目标点之后、
   它更早的值已被清理时，回放把「目标点之前没有保留写入」读成空并清掉它——这正是决定 7 要禁止的静默清空，只是换了个形状。

两者同源：**判据是回放读之外的第二份读**。`replayStates` 已经按 `(record, field)` 给出「目标点及之前最后一条保留写入」
（`DISTINCT ON (record_id, field_id) ... ORDER BY ... seq DESC`），而 `recordHistories` 又对同一张 `operations` 表做一次
`count(*)` / `min(created_at)` / `array_agg(DISTINCT field_id)` 的分组扫描，把答案再猜一遍。两次读不共享事实，判据只能保守。

同一张表级恢复还有第二个「第二份读」：受影响行集。`restoreRecordsOf` 把整张表的行（含 `data`）读进内存，再由进程内 adapter
`matchesPredicate` 逐行过滤；行谓词的 SQL 文本生产者是 `query` 的 `catalog.scopeClause` / `predicateClause`，这条路径完全绕开它。
对一张大表，这既是一次全表读，也用不上字段的表达式索引（`internal/data/index.go` 只为索引字段建表达式索引）。

依赖方向是硬的：`query` 导入 `records`（`records.ReadScope`、算子语义表），所以 `records` 不能导入 `query`；`app.Build` 先造
`records`，`query.New` 再依赖它。同一形状已经出现过两次：`io` 的导出用 `query` 枚举行，`collab` / `link` 的环用后置绑定 +
`Ready()` 门禁。

## 决定

### 1. 完整判据下沉到单元格，唯一产地在回放读

单元格 `(record, field)` 在目标点 `T` **可回答**，当且仅当：

- 回放读在该单元格上返回了一条保留写入（其 `seq` / `created_at` ≤ T），或
- 该记录的 `records.created_at` 不早于保留窗口下界 `cutoff`。

两条事实分别来自回放读与 `recordColumns` 已读出的 `created_at`，没有第三处。判据依赖一个前置条件：**目标点本身在窗口内**；
`restorePointOf` 已经保证（`to_time` 早于 `EarliestAt`、`to_seq` 早于 `EarliestSeq` 都是 422）。所以「目标点在窗口内」不只是
请求合法性，它是判据的一部分，注释必须与判据写在一起。

为什么精确：`PurgeOperations` 按 `created_at < cutoff` 删除，被删的写入一定比任何保留写入更旧，也一定不晚于 `T`（`T ≥ cutoff`）。
所以「存在 ≤ T 的保留写入」时，`DISTINCT ON` 取到的就是要找的那一条，值是精确的；不存在时，该单元格在 T 上要么从未写过、
要么写入已被清掉——只有「记录生在窗口内」能排除后者（记录生在窗口内 ⇒ 它的每条写入都晚于 `created_at` ≥ cutoff，没有被删过）。
这条推理用到一个写路径不变量：**每条 `operations.created_at` 不早于其记录的 `records.created_at`**。实现票要把它写成断言
（同一张表上 `op.created_at < record.created_at` 的行数必须为 0），不能只留在注释里。

由此：

- 删除 `historySpan`、`recordHistoryRow`、`recordHistories`、`completeSince`、`covers`、`cellsCovered`。
  **`historySpan` 不保留任何字段**：判据需要的两条事实分别属于回放读与记录行。
- `replayChanges` 不再接收历史跨度；它接收记录本身（`created_at`）与回放结果，用 `s.historyCutoff(tenant)` 判可回答性。
- 不可回答的单元格**逐个跳过**并给一条 `history.incomplete`（`field_id` 指明单元格），同一记录其余可回答的单元格照常重放；
  「整条跳过」取消。当前为空、目标不可回答的单元格不告警：它本来没有东西会被清掉。
- 「目标点为空」变成**可判定**：记录生在窗口内且目标点之前没有该单元格的写入 ⇒ 目标值为空 ⇒ 照常清零。这是本票要消掉的缺口。
- 告警形态从「记录级一条」变成「每个不可回答的非空单元格一条」；`RestoreWarning.field_id` 在这类告警上必填（字段本就存在，
  `openapi.yaml` 的 schema 不需要改）。

### 2. 表级恢复的行集由 query 编译：records 声明端口，query 实现

端口由消费者 `records` 声明（依赖倒置）：

```go
// ScopeClause is one parameterized SQL fragment over the records table.
type ScopeClause struct {
	SQL  string
	Args []any
}

// RowScopeCompiler compiles a stored row predicate into SQL. query implements
// it; records holds it as a late-bound seam (query imports records).
type RowScopeCompiler interface {
	RowScopeClause(ctx context.Context, scope ReadScope, firstArg int) (ScopeClause, error)
}
```

`query` 实现它，只复用现有入口：`newCatalog` + `resolveLookups` + `predicateClause`（「把一条行谓词编译成 SQL」的唯一产地）。
契约写进接口文档与 [queries.md](../queries.md)：

- 片段只作为 `WHERE` 的 AND 项使用；外层关系必须原样叫 `records`（lookup 片段用 `records.id` 关联，内层 `data` 指目标行别名 `t`）。
- 值只经参数传递；占位符从 `firstArg` 起编号，`Args` 顺序对应。
- 谓词 `Restricts()` 为假 ⇒ 空片段（不加 AND），与读路径一致。
- 谓词无法求值（未知字段、算子不适用、比较值非法）⇒ 编译成 `FALSE`，不是空片段、不是 500：空片段等于「放行所有行」，
  正是决定 7 的另一面。

`restoreRecordsOf`（计划与执行两条路径共用）把片段 AND 进自己的语句；`PlanTableRestore` / `restoreAllOne` 的进程内过滤删除
——表级恢复的行集只有一处产地。

其余路径继续用进程内 adapter：单记录恢复、`apply` 第 7 步的写时校验、评论、导入。[GLOSSARY.md](../../GLOSSARY.md) 的
「行谓词语义」已经写明读路径编译 SQL、写路径进程内求值，两个 adapter 是既有契约；写时校验判的是「这次写入写完后的行」
（作用于 `merged` 与派生值），SQL 预筛替代不了它，也不许再添第三个 engine。

### 3. 绑定方式：后置绑定 + Ready() 启动失败

`records` 加 `BindRowScopeCompiler`；`app.Build` 在 `query.New` 之后绑定（与 `BindPublisher`、`BindFieldValidator` 同一位置、
同一理由）；`records.Ready()` 把缺失的端口报成启动失败，`app.Build` 返回错误——**不设请求期降级**。

- 构造期注入不可能：`query` 导入 `records`，构造顺序是 `records` → `query`，这是 import 图决定的，不是风格。
- 门禁已经存在（`app.Build` 最后一步的 `recordsSvc.Ready()`），不需要新机制。
- 请求期错误会把装配缺陷降级成 500 / 403，与 `d031bf2`、`97e1c98` 的判据相反：装配期能证明的事实不该留到请求路径再证明一次。
- 装配影响：`testutil.NewStack` 走 `app.Build`，不用改；`internal/collab/harness_test.go` 手装图不调 `Ready()`，也不用改；
  `internal/records/wiring_test.go` 的 `TestReadyRejectsUnboundCycleSeams` 要加第三个 seam 的绑定。

### 4. 索引与成本

- 删掉 `recordHistories` 的分组扫描（每张表 180 天 `operations` 上的一次 `count(*)` + `array_agg(DISTINCT field_id)`），这是净收益；
  20d 的 ADR（ADR-0015，`docs/adr/0015-table-restore-batching.md`）把「一次性读三份集合」列为单事务的代价之一，本决定把它降为两份
  （记录行 + 回放读），不改 20d 已冻结的单事务与取消语义。
- `replayStates` 保留。`(table_id, seq)` 与 `(table_id, record_id, field_id, result_version DESC, seq DESC)` 让 `to_seq` 形态的
  `DISTINCT ON` 分组键命中索引前缀，不必重排整表；`to_time` 形态（`created_at <= t` + `ORDER BY record_id, field_id, seq DESC`）
  与 `(table_id, created_at DESC)` 不完全匹配，是否补索引由实现票的基准决定（见未决 1）。
- 行集过滤从 Go 挪进 SQL 之后，谓词能命中字段表达式索引，也不再为不可见的行读 `data`。

### 5. 不做的部分

- 不改单记录恢复的错误语义（`perm.row_forbidden`、404 不泄露存在性）。
- 不引入历史快照表（ADR-0012 决定 1 不变）。
- 不把两个 adapter 合并成一个，也不新增第三个 engine。
- 不动表级恢复的单事务 / 取消语义与 10,000 上限（那属 20d）。
- 不改 `openapi.yaml`、不加路由、不改响应字段集合。
- 不把表级恢复改成流式 / 分批读取整表行（相邻问题，见未决 2）。

## Consequences

- 「能不能答」与「答案是什么」来自同一次读：判据不会比回放读更宽，工单 08 的 `recordHistories` 分组扫描随之消失。
- 表级恢复从「整条跳过」变成「逐单元格跳过」：一次误改之后能恢复的部分更多，但客户端必须按 `field_id` 处理告警——
  这是行为变化，契约字段不变。
- 代价一：`operations.created_at ≥ records.created_at` 成为判据前提，实现票必须加断言。夹具里「只把 operation 推老、
  记录仍是今天创建」的构造（`write_modes_test.go` 的 `ageOperations` / `ageFieldOperations` 用例）描述的是不可达状态，
  必须连记录行一起推老；断言本身（不写、不清空、版本不变）不变。
- 代价二：表级恢复依赖一个读切片的编译器，架构上多了一个后置接缝；换来的是行谓词 SQL 文本只有一处产地，
  且与列表 / 聚合 / 导出用同一份编译产物。
- 与 ADR-0012 决定 7 的关系：规则不变（不许把「没有保留写入」读成空），变的是判据从代理指标变成精确判据。
- 与 ADR-0014 决定 4 的关系：仍然「用能不能答判断前置条件」，只是粒度从记录降到单元格。
- 与 20d（ADR-0015，`docs/adr/0015-table-restore-batching.md`）的关系：不分批、单事务、取消全量回滚、10,000 上限与
  `RestoreProgress` 契约全部不变；本决定只改判据与行集来源，并把该 ADR 记下的「三份集合」降到两份。

## 备选与否决理由

1. **把行谓词 SQL 编译器下沉进 `records`，`query` 调 `records`。** 否决：查找引用（lookup）的编译要解析目标表、
   读取者可见字段与目标行谓词（`resolveLookupTarget` → `records.ReadScope` + policy），还带着读侧的 `errs` 错误码；
   搬进 `records` 是搬家而不是集中（ADR-0014 决定 5），并且 `records` 会同时持有读管线。
2. **新开叶子包放算子语义表 + 编译器，让两边都下降，端口就成了构造期输入。** 否决：`ReadScope` 与 lookup 解析仍然指向
   `records`，环不消失（新包要导入 `records`），净增一个包；把一个真实存在的环换成两个。
3. **端口返回受影响记录 ID，由 `query` 执行查询。** 否决：多一次往返加一个可能很大的 ID 数组，恢复仍要按 ID 回读整行；
   `records` 表的写路径读法留在它自己手里更省事。
4. **完整判据交给 `query`，用 SQL 一次算出来。** 否决：`operations` 的事实源、保留窗口与清理调度都在 `records`，
   读切片不该持有历史语义。
5. **只把判据改精确，保留「整条跳过」。** 否决：这正是本票要消掉的能力缺口；而且「整条跳过」会连带放弃可回答的单元格。
6. **所有单元格都不可回答时退回一条记录级告警。** 否决：两套告警形状，客户端要按数量分支；统一成「每个不可回答的
   非空单元格一条」更容易核对（`WarningTotal` 仍是真实计数，`Warnings` 仍截断到 100 条）。

## 迁移与测试改动清单

实现票（另开）按顺序：

1. `internal/records/restore_store.go`：删除 `historySpan` / `recordHistoryRow` / `recordHistories` / `completeSince` / `covers`；
   `replayStates` 不变。
2. `internal/records/restore.go`：`replayChanges` 改为按单元格判可回答性（`record.CreatedAt` vs `historyCutoff`），
   不可回答的单元格产出带 `field_id` 的 `history.incomplete`；`PlanTableRestore` / `restoreAll` / `restoreAllOne` 去掉
   `recordHistories` 与进程内行谓词过滤；`restoreRecordsOf` 接受并 AND 行谓词片段。
3. `internal/records/service.go` 与装配：`ScopeClause`、`RowScopeCompiler`、`BindRowScopeCompiler`，`Ready()` 增一项。
4. `internal/query`：导出 `RowScopeClause(ctx, scope, firstArg)`（`newCatalog` + `resolveLookups` + `predicateClause` + `rebase`）。
5. `internal/app/build.go`：`query.New` 之后 `recordsSvc.BindRowScopeCompiler(querySvc)`。
6. 测试：
   - 改：`internal/records/write_modes_test.go` 的三条历史不完整用例——夹具把记录行一起推老（`records.created_at`），
     `TestRecordRestoreKeepsCellsWhoseHistoryWasPurged` 与 `TestTableRestoreSkipsRecordsWhoseHistoryWasPurged` 的告警数
     从 1 变 2（每个不可回答的非空单元格一条），`TestRecordRestoreKeepsCellsWithoutRetainedWrites` 的告警数仍为 1
     但 `field_id` 指向被清过的那一格；「不写、不清空、版本不变、operations 不增」的断言全部保留，不放宽。
   - 加：记录生在窗口内、目标点为空 ⇒ 清零（当前判据判不了的那条）。
   - 加：唯一保留写入在目标点之后 ⇒ 目标点不可回答、不清空（`covers` 的漏洞）。
   - 加：表级恢复只重放行谓词内的行，谓词外的行不改也不读；10,000 上限只数谓词内的记录。
   - 加：不可求值的行谓词 ⇒ 恢复 0 条（`FALSE`），不是全表。
   - 加：`operations.created_at < records.created_at` 的行数为 0（写路径不变量）。
   - 改：`internal/records/wiring_test.go` 的 `Ready` 用例加第三个 seam。
   - 加：`query` 侧端口与 `scopeClause` 的一致性用例（同一谓词、同一 fields，片段选出的行与列表页一致；
     `predicate_parity_test.go` 的差分矩阵扩到这个入口）。
7. 文档：[records.md](../records.md) §恢复 规则 6（两级判据 → 单元格判据 + 逐单元格告警）、[queries.md](../queries.md)
   行谓词入口、[m2-acceptance.md](../m2-acceptance.md) 的「遗留与后续」20e 行；`ARCHITECTURE.md` §7 的 ADR 索引在
   里程碑收尾时与其他 ADR 一起改，本票不动；`docs/api/` 与 `openapi.yaml` 无需改。

## 未决问题

1. `to_time` 形态的回放读（`created_at <= t` + `ORDER BY record_id, field_id, seq DESC`）在 `operations` 上的计划：
   现有 `(table_id, created_at DESC)` 不匹配排序键，可能落到大排序。加 `(table_id, record_id, field_id, created_at DESC)`、
   还是只在基准上接受，由实现票用 1e5 行基准定夺。
2. 表级恢复仍把谓词内的行连同 `data` 一次读进内存；谓词进 SQL 只缩小了集合，没有改变「全量读」的形态。
   20d 已经裁决 M2 不分批（ADR-0015，`docs/adr/0015-table-restore-batching.md`）：整段恢复是一个事务、集合一次读完。
   改成流式读属于上限抬高之后的既定路线（ADR-0015 备选 A），不在本票范围。
3. `warnings` 截断上限 100（`restoreWarningLimit`）与逐单元格告警的交互：10,000 记录的表可能远超 100 条，
   `WarningTotal` 仍报真实数；要不要按记录聚合展示是产品口径，留给实现票与前端。
4. 「记录生在窗口内」用的是 `records.created_at`。若将来出现「记录复制 / 迁移保留原始时间」的写入，它就不再是唯一证据，
   需要一条显式的创建事件；现在它是唯一来源，由第 6 条的不变量断言兜底。
5. 行谓词片段在恢复事务内编译，而 lookup 目标元数据的解析走 pool（与现有读路径一致，在事务外解析）。
   元数据并发变更时的窗口与读路径相同；是否要在恢复里冻结字段定义快照，不在本票范围。
