# 表级恢复不分批：单事务原子回滚优先于进度颗粒度

状态：已采纳（M2 收尾，工单 20d；「分批」的完整设计保留为规格变更后的既定方案，实现另票）

## 上下文

现状（`internal/records/restore.go`）：

- `RestoreRecordLimit = 10_000` 是编译期常量，规格固定（[FEATURES.md](../../FEATURES.md) 限额表），不可热更、不可按租户覆盖。`PlanTableRestore` 在排队前用它把超限变成同步 422；`restoreAllOne` 在执行期再查一次，防止表在排队之后变大。
- `TableRestore` 走 `runWrite`（`internal/records/session.go`），事务第一步是 `data.Service.LockTable`（`SELECT … FOR UPDATE`，`internal/data/service_field.go`）：**整个重放期间持有该表的行锁**，同一张表上的其它写事务排队等它提交或回滚。`writeSession` 的注释把这一顺序写成写入路径的一部分。
- `restoreAll` 在循环之前**一次性**读三份集合：`restoreRecordsOf`（`ORDER BY id`，`internal/records/restore_store.go`）、`replayStates`、`recordHistories`；之后逐条 `restoreAllOne` → `apply(ModeReplay)`，每处理完一条上报一次进度。
- 取消语义写在类型注释里：`RestoreProgress`「A non-nil error aborts the restore and rolls its transaction back, which is how a cancelled attempt stops」；循环里每条记录之前还查一次 `ctx.Err()`。
- 排队与执行：`SubmitTableRestore` → `PlanTableRestore`（读走连接池，不加锁）→ `jobs.Submit`；worker 在 `internal/app/restore_job.go` 把 `done/total` 映射成 `percent` 与 `phase=restoring`。`jobs` 侧的一切写入（进度、续约、终态）都带同一条 owner 谓词（`internal/platform/jobs/lease.go` 的 `ownedRunning`）。

规格与验收（决定了本次裁决的边界）：

- FEATURES.md F-CLB-005 明文「表级恢复异步（202 + `table_restore`），worker 在**单事务**内重放，进度按已重放记录数推进」，验收里写「Given 表级恢复被取消，Then 事务整体回滚、任务 `cancelled`、库里看不到任何写入」。
- [M2 验收矩阵](../m2-acceptance.md) 把「表级恢复……分批 + `jobs` 进度/租约，先裁决取消语义」留给了本票。
- [retro §8](../retro/2026-12-02-refactor-07.md) 建议改分批，并点名 `TestTableRestoreRollsBackWhenTheAttemptIsCancelled` 与 `TestTableRestoreJobCanBeCancelledWhileRunning` 的「单事务原子回滚」断言要先改。

要裁决的五个问题：分批边界（记录数还是主键游标、每批一事务、批间是否释放表锁）；取消语义（已提交批次保留还是全量回滚）；进度与租约（如何用现有 Lease 防止两个恢复并行、进度写入与终态写入的同源窗口，参考 `1e8596e` 与 [docs/jobs.md](../jobs.md) §10）；失败语义（第 N 批失败时告警与审计写什么）；需要改的断言与文档。

## 决定

1. **M2 内不分批：一次表级恢复是一个事务、一次提交、至多一条摘要帧。** 规模由 `RestoreRecordLimit` 管住，不由批大小管住；`record_ids` 收窄与 `to_seq`/`to_time` 目标点都不改变这个形状。理由三条：
   - 规格先定：F-CLB-005 的「单事务内重放」与「取消 → 事务整体回滚、库里看不到任何写入」是两条验收。分批 + 已提交保留会同时违反它们，而这是规格变更，不是 ADR 可以单独推翻的实现细节。
   - 语义一致：恢复的表达是「把表回到历史点 P」。部分提交会把表停在 P 与当前状态之间某个从未存在过的点；[ADR-0012](0012-history-retention-and-restore.md) 决定 6 已经为「不允许按不完整的日志恢复出一份看起来正确的数据」立过同一条判据，分批等于把这条原则从「日志不完整」扩大到「执行不完整」。
   - 代价不对称：分批买到的只有「批间释放表锁」与「取消后部分工作存活」。前者把并发写放回恢复的中间态（危害见备选 A），后者要求新增守卫、新失败码、按批拆审计与摘要帧、以及 jobs 结果形态变更；在 10,000 上限不变时，这些只换来更小的锁窗口，而锁窗口本来就是这个常量存在的目的（`restore.go` 顶部的常量注释）。
2. **取消语义冻结为全量回滚。** 事务整体回滚之后与提交之前逐字节相同：本次恢复的 `operations`、`records.version`、`tables.seq`、`history.restore` 审计、`table_changed` 摘要帧全部不存在。Job 终态 `cancelled`；`progress` 被框架写成 100（`internal/platform/jobs/worker.go` 的 cancelled 分支），它只表示「这次执行已结束」，**不是**「写入了 100%」；`phase=cancelled`；`result` 为空（`finishJob` 用 `jsonOptional` 写 NULL）。取消的生效点是记录之间：`restoreAll` 每条前查 `ctx.Err()`，`Run.Progress` 在取消标记或丢租约之后直接返回 `context.Canceled` 而不写库，所以最坏取消延迟 = 一条记录的重放（含关系派生与索引维护）。由此得到不变式：**`job.result` 存在 ⟺ 有写入提交**；`TableRestoreResult.records_changed` 只表示「本次恢复写了多少条」，不表示「恢复进行到哪」，没有分批就没有「已提交条数」。`RestoreProgress` 的契约不变：返回错误 = 中止并回滚，它不能用来「提交到第 N 条」。两种选择的报法对比：本决定下用户看到的是 `cancelled` + 库里没有任何写入，`records_changed` 根本不出现在结果里；选「已提交批次保留」（备选 A）的话，用户同样是 `cancelled`，但库里有部分写入，`records_changed` 只能表示已提交条数，而 jobs 状态机没有「部分完成」这个终态，`partial` 只能放进 `result`——框架现在不写（见未决 2）。同一个终态、两种完全不同的库内事实，是本决定不选分批的直接原因。
3. **进度语义冻结。** 分子是已处理记录数（含被跳过、无改动的记录），分母是执行侧读到的记录数（`restoreAll`），不是排队时的计划数；`phase=restoring`。它表示「重放走到哪」，不表示「已提交多少」，客户端不得用它推算写入量；失败与取消后进度停在最后一次成功写入的值，终态写入再把它推到 100。
4. **并发与租约：不新增队列唯一约束，也不新增表级 advisory lock。**「同一张表同时只有一次恢复在写」由表行锁结构性保证：第二个恢复的 `LockTable` 在第一个提交或回滚之前拿不到，因此它既不写、也不会读到一个半完成的表；这一点跨进程成立，不依赖 worker 池形态。`jobs.tenant_concurrency`（默认 1，`internal/platform/jobs/service.go` 的 `DefaultTenantConcurrency`；认领时 `claimNext` 用 `tryTenantLock` + `countRunning` 计数，`internal/platform/jobs/store.go`）只是同一进程内更粗的一道限制，把它调大不破坏不变式，只会让第二个任务更早卡在锁上。第二个恢复在前一个提交之后重放到同一点 → `records_changed=0` 的 succeeded；客户端把 0 当作「无需恢复」，不需要 409。进度写入与终态写入的同源窗口按决定 6 修：现有 `setProgress` 的 UPDATE 只有 owner 谓词，会把 `phase=cancelling` 盖回 `restoring`，而表级恢复正是「长时间持续上报进度」的形态，是这条已知窗口的首要受害者（[docs/jobs.md](../jobs.md) §10，`1e8596e`）。取消与终态的另一个窗口保持现状：终态写入先提交则取消返回 409 `job.not_cancellable`，`TestTableRestoreJobCanBeCancelledWhileRunning` 已经容忍这个 409，实现票不得为了「必回 200」去掉这段容忍。
5. **失败语义冻结：没有「第 N 批」。** 任何失败都整滚——字段校验、唯一值、行谓词、关系派生、索引维护、执行期触及 `errRestoreRecords`、ctx 超时或取消。库里只留 `job.fail` 审计（`internal/platform/jobs` 的终态写入与 `auditAction`）与 error 日志，没有 `history.restore`、没有摘要帧、`tables.seq` 不前进；因此「前 N-1 批已提交要不要告警」这个问题不存在。任务可 retry：`failed` 且 `attempt < max_attempts` → 新任务、同参数（`POST /v1/jobs/{id}/retry`）；恢复没有暂存输入，不需要 `RetryGuard`。进程被杀或租约丢失与失败同形：事务随 ctx 取消回滚，扫描回收后新 attempt 重跑（[docs/jobs.md](../jobs.md) §4），同样没有「已提交部分」。
6. **伴生修复（本次裁决要求，实现票执行）。** `internal/platform/jobs/store.go` 的 `setProgress` 改成「进度照写、phase 让位」：`UPDATE jobs SET progress=$3, phase = CASE WHEN phase = 'cancelling' THEN phase ELSE $4 END WHERE <ownedRunning>`；不能用「0 行即丢租约」绕过，那会把一次正常取消报成丢租约。补 `internal/platform/jobs/worker_test.go` 的 `TestProgressKeepsTheCancellingPhase`；`docs/jobs.md` §10 的「已知窗口」改为已消除，并写明取消回读那半条窗口仍走 409 的既有处理。这是将来任何分批方案（备选 A）的硬前提：分批之后进度写入次数按批增长，窗口暴露面只会更大。

## Consequences

- 表级恢复的可预测性优先于可中断粒度：10,000 条以内，一次恢复要么全发生、要么全不发生；客户端只看 `status` 与 `result` 两个字段就能判断「库里有没有变」。
- 代价是恢复期间该表的写入被行锁挡住（最长 = 一次 10,000 条的重放加提交）。可用性靠上限与运维窗口管理，不靠分批。
- 恢复期间写入方看到的是「等一会儿再成功」，而不是「编辑被恢复吃掉」；取消之后重试是安全的，因为取消与失败都不留痕。
- 若将来规格抬高上限，备选 A 就是既定路线；届时需要一并改的是 jobs 的结果形态与规格文本，而不是恢复包的局部改动。
- 与 [ADR-0012](0012-history-retention-and-restore.md) 的关系：决定 1 让「表级恢复以单事务提交」继续成立；决定 2 与 `RestoreProgress` 的契约互为表里。与 [ADR-0008](0008-async-jobs-and-artifacts.md) 决定 6（导入单事务、失败或取消整体回滚）一致：本里程碑的批量写默认原子。

## 备选与否决理由

### A. 每批一个事务、已提交批次保留（主推候选，本轮否决）

设计（若开启，照此实现）：

- 边界：按**记录数**切批加**主键游标**推进——`restore.batch_records`（默认 1,000）与 `WHERE id > $cursor ORDER BY id LIMIT $n`。id 是 ULID（`internal/platform/idgen`），字典序即创建序，`restoreRecordsOf` 已经 `ORDER BY id`。
- 每批一个 `runWrite`：拿表行锁 → 重放 → 提交 → 释放；批间没有锁。
- 取消：只提交完整批，当前批回滚。`records_changed` 只报已提交条数。
- 进度：每批结束后上报 `batch/batches`；`phase` 保持 `restoring` 或带上批号。
- 审计与广播：每批一条 `history.restore` 审计（`scope=table`，带 `batch`/`batches`/`records_changed`/`seq_from`/`seq_to`）与一条 `table_changed` 摘要帧；总账放在结果里。

否决理由：

1. 违反两条明文验收（见决定 1），必须先改规格。
2. 部分提交把表停在不存在的历史点：一次「恢复」之后，表的状态无法用任何 `to_seq`/`to_time` 复述，用户也无法再表达、再撤销这个中间态。
3. 批间释放表锁后，并发写与恢复交错，同一张表上「谁的编辑活着」取决于时序：已恢复记录上的后续编辑保留，尚未恢复记录上的编辑被下一批覆盖；被覆盖的编辑还会在历史里变成一次看起来正常的新写入。
4. 要守住「恢复到点 P」的语义，就必须新增批间守卫：批前读高水位（开始时的 `tables.seq`），批前与批后检查 `operations` 中 `seq > 高水位` 且 `request_id <> 本次任务 id` 的行，命中即中止并新增失败码。这条守卫本身是新语义（用户的正常编辑会让恢复失败），需要规格与文案裁决。
5. 每日 retention purge（`internal/records/history_purge.go` 按表分批删 `operations`）可能在批间删掉后几批依赖的历史，让前后批的「历史是否完整」结论不一致；单事务一次性读完三份集合，天然免疫。
6. 收益只在上限抬高之后显现，而上限是规格常量。

### B. 按记录数分页用 `OFFSET`

否决：批间有插入或删除时会跳过或重复；ULID 主键游标已经就位。

### C. 单事务内用 `SAVEPOINT` 分批

否决：表锁与事务时长不变（那正是分批要解决的问题），只降低内存峰值；取消仍要回滚全部，语义与现在相同却多了实现复杂度。

### D. 抬高上限（例如 100,000）仍单事务

否决（本轮）：`restoreAll` 一次性把 records、replay、histories 三份集合读进内存，锁窗口与内存都随上限线性放大；要走这条必须先做 A。

## 迁移与测试改动清单

### 现在（本票只出 ADR，以下由实现票执行）

1. `internal/platform/jobs/store.go`：`setProgress` 保留 `phase=cancelling`（决定 6）。
2. `internal/platform/jobs/worker_test.go`：新增 `TestProgressKeepsTheCancellingPhase`（取消已落库后的一次进度写入：`progress` 更新、`phase` 仍为 `cancelling`、不返回 `ErrLeaseLost`）。
3. `internal/records/restore_table_test.go`：
   - `TestTableRestoreRollsBackWhenTheAttemptIsCancelled`：**断言不改**（`errors.Is(err, context.Canceled)`、`operationCount` 不变、三条记录值不变、`summaryList()` 空）；补两条断言（`history.restore` 审计 0 条、`tables.seq` 不变）；注释改成「本用例同时守着两个事实：重放是单事务，取消即全量回滚」。
   - `TestTableRestoreJobCanBeCancelledWhileRunning`：**断言不改**；补一条 `job.result` 为空（取消不产生结果），注释写明被取消的那次 attempt 停在锁等待、事务还没开始写。
   - 新增 `TestTableRestoreSerialisesOnTheTableRowLock`：用一个会阻塞的 `RestoreProgress` 把第一次恢复卡在事务内，第二次 `TableRestore` 在同一张表上必须阻塞且零写入；放行第一次之后第二次以 `records_changed=0` 成功。证明并发不变式来自行锁，而不是 `jobs.tenant_concurrency`。
   - 新增 `TestFailedTableRestoreLeavesNoWritesAndNoResult`：用返回非取消错误的 progress（或执行期触顶）让任务失败，断言 `status=failed`、`result` 空、零 operations、零 `history.restore`，且该任务可 retry。
4. `docs/records.md` §恢复：补「重放期间持有表行锁；整段恢复是一个事务，取消即全量回滚，所以 `progress` 只表示已处理记录数，不表示已提交」；「已知取舍」补「同一张表并发两次恢复被行锁串行化，第二次以 0 条改动成功」。
5. `docs/jobs.md` §10：按决定 6 把「已知窗口」改成已消除，并写明取消回读那一半仍走 409 的既有处理。

### 若将来分批（规格先改，然后同一张票一次做完）

1. `internal/records/restore_table_test.go`：
   - `TestTableRestoreRollsBackWhenTheAttemptIsCancelled` → 改成 `TestTableRestoreKeepsCommittedBatchesOnCancel`：3 条记录加测试钩子把批大小设成 1，第 2 条时取消；断言第 1 条已回到目标值、第 2/3 条未变、`history.restore` 审计 1 条（`batch=1/3`）、摘要帧 1 条（`records_changed=1`）、job `cancelled`、`result.records_changed=1`、`result.batches_committed=1`、`result.partial=true`。
   - `TestTableRestoreJobCanBeCancelledWhileRunning` → 改成 `TestTableRestoreJobCancelledOnTheFirstBatchWritesNothing`：锁住表行后取消，断言 `batches_committed=0`、零写入、`result.partial=true`。
   - 新增 `TestTableRestoreAbortsWhenAConcurrentWriteLandsBetweenBatches`（守卫：用非本任务的 operation 制造并发写）与 `TestTableRestoreBatchCursorDoesNotDrift`（批间插入一条记录，断言不跳过、不重复）。
2. `internal/platform/jobs/worker.go`：`execute` 的 `cancelled` 与 `failed` 分支要带上 handler 的部分结果（现在 `Outcome{Status: StatusCancelled, Progress: 100}` 丢掉 `result`）；`internal/platform/jobs/worker_test.go` 补对应断言。
3. `internal/app/restore_job.go`：progress 回调改成按批上报（`batch`/`batches`）。
4. 规格与文档：FEATURES.md F-CLB-005 的「单事务」与「取消 → 事务整体回滚」两处；`docs/records.md` 的「任务与广播」与「已知取舍」；`docs/jobs.md` §1 的「导入是单事务、取消整体回滚」需要写清恢复是否例外，或把两条口径统一。

## 未决问题

1. `RestoreRecordLimit` 是否提高或改成可配置，是产品与规格决定（FEATURES.md 限额表）。本次裁决把「分批」挂在这个触发条件之后，不自行推翻。
2. 若分批：`cancelled`/`failed` 的部分结果如何暴露。现在 `jobs` 只在 succeeded 分支写 `result`，`JobError` 只有 `code`/`message` 没有 details；要么放开 `result`（推荐，与 succeeded 同源），要么只写审计（客户端看不全）。这需要 jobs 票面裁决，恢复票不能单方面改。
3. 若分批：批间并发写守卫的失败码命名、重试建议，以及「你的编辑被恢复撤销」的提示文案。
4. 单事务的取消延迟上限（最坏 = 一条记录的重放加提交）是否可接受；要更短的取消响应，得先回答第 1 条。
5. 恢复持锁时长的运维口径：是否在锁等待超过 N 秒时告警（现在没有阈值）。
