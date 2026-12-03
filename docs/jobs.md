# 异步任务与产物存储

导入、导出、审计异步导出、表级恢复、搜索重建都跑在同一个任务基座上：一张 `jobs`
表、一张 `job_artifacts` 表、一个带租约的 worker 池，以及本地磁盘上的产物目录。
本文件写清状态机、一次执行的身份与租约、产物路径、暂存输入、过期与运维动作。

实现：`internal/platform/jobs`（平台切片，不含业务规则）；迁移 `0010_jobs.sql`。

## 1. 什么时候用任务

只要一次操作「耗时长、产出文件、需要进度或取消」，就走任务；不要为它新开同步端点。
任务只描述执行事实，业务数据是否写入由调用方的事务决定：

- 导入在**单一事务**内提交，失败或取消整体回滚（任务状态不替代行/审计证据）。
- 导出的产物只属于成功的执行；失败或取消的 attempt 会删除自己产出的产物。

## 2. 状态机

```
pending ──► running ──► succeeded
   │           ├─────► failed
   │           └─────► cancelled
   ├──────────────────► cancelled
   └──────────────────► expired
```

| 迁移 | 触发 | 说明 |
|---|---|---|
| `pending → running` | worker 认领 | 写 `worker_id`、`lease_until`，`attempt + 1`，首次写 `started_at` |
| `running → succeeded` | handler 正常返回 | `result` 存 handler 的返回值 |
| `running → failed` | handler 返回错误 / 无 handler / 租约耗尽 | `error = {code, message}` |
| `running → cancelled` | 取消请求后 handler 退出 | 只有 handler 返回后才会落库，避免「已取消但数据已提交」 |
| `pending → cancelled` | 取消请求 | 立即终态 |
| `pending → expired` | 维护扫描 | 超过 `expires_at` 仍未被认领 |

终态是最终状态：**不回到 pending**。重试会新建一条任务记录（见 §8），因此一条记录
始终对应一次执行，历史不会被改写。非法迁移在 Go 侧（`canTransition`）与 SQL 侧
（每条 UPDATE 都带期望的源状态）同时被拒绝。

`attempt` 是**已执行次数**：认领时 +1，所以新任务第一次执行后为 1。

## 3. 一次执行：Run、身份与租约

一次执行由 `*jobs.Run` 表示，handler 只通过它工作：

```go
type Handler func(ctx context.Context, run *jobs.Run) (map[string]any, error)
```

**身份**：`run.Context(parent)` 返回已带 `tenant_id`、`actor` 与 `request_id` 的
context（`request_id` 取任务 id，便于把日志、审计行与记录操作串起来）。worker 的 ctx
是进程上下文，没有任何请求身份；handler 不得自己从 `run.Job` 重建——漏掉一行就会把
租户读成空串，产物因此永远删不掉（这正是 F-PLT-005 曾经失效的原因）。
`Run.Context` 只服务进程内的后台执行，不参与 HTTP 中间件链：请求侧的身份仍由
`reqctx` 中间件写入。

**租约（Lease）**：`run.Lease()` 回答「这行还属不属于我」，也是所有属于 owner 的写入的
唯一门槛：

```go
type Lease interface {
	Renew(ctx context.Context) error
	Owned(ctx context.Context) (bool, error)
	Progress(ctx context.Context, percent int, phase string) error
	Release(ctx context.Context, outcome Outcome) error
	Artifacts() ArtifactStore
}
```

- `Renew` 只在租约**尚未过期**时续约（`UPDATE ... AND lease_until > now`）：过期即视为
  可能已被回收，worker 不再复活它。续约失败返回 `jobs.ErrLeaseLost`。
- `Progress` 与 `Release` 的 UPDATE 都带同一个 owner 条件（`id=$1 AND worker_id=$2 AND status='running'`），集中定义在 `internal/platform/jobs/lease.go` 一处；维护扫描用另一条「租约已过期」的谓词，见 §4。
- `Release` 在一个事务里写终态与审计；行已被新 attempt 占用时返回 `ErrLeaseLost`，
  不写任何东西。
- 内存里的 attempt 另有 `lost` 标记：心跳发现租约丢失后立刻取消 handler，`execute`
  看到 lost 就不再写终态（SQL 的 owner 条件是第二道闸）。
- `run.Artifact(...)` 写产物；失败/取消的 attempt 通过 `lease.Artifacts()` 删除自己写出
  的行与文件，租户来自 Run 而不是 ctx。

## 4. worker 与维护扫描

- worker 池在 `app.Build` 装配、由组合根 `Start`/`Close`，默认 2 个（`jobs.workers`）。
- 单租户并发默认 1（`jobs.tenant_concurrency`）：一个租户的批量导入不会占满线程池。
  认领时用事务级 advisory lock 锁住租户，避免两个 worker 同时把同一租户的并发抬到 2。
- 认领写 `lease_until = now + 30s`；worker 每 10s 续约一次。续约失败（行不再属于自己，
  或租约已过期）说明该 attempt 已被回收：它停止执行并丢弃结果。
- 维护扫描每 30s 跑一次 `Expire`：
  1. 租约过期的 `running`：`attempt < max_attempts` 则重排为 pending（下次认领 attempt+1），
     否则置 `failed`（`error.code = job.lease_expired`）。两步都带「租约已过期」的谓词，
     所以扫描读到租约之后又被续约的行不会被覆盖。
  2. `pending` 且超过 `expires_at`：置 `expired`。
  3. 产物超过 7 天：删字节、打 `deleted_at`、写 `artifact.expire` 审计（见 §7）。
  4. 终态任务超过 30 天：删除任务记录（产物行级联删除，残留文件一并清理）。

进程正常关闭时，正在执行的任务**故意留在 running**：租约到期后由下一个进程回收，
这与 worker 崩溃是同一条路径。

## 5. 产物

- 根目录 `ARTIFACT_DIR`（默认 `./data/artifacts`）；目录结构 `<tenant>/<job>/<artifact>`。
- 三段全部是服务端生成的 ID，**调用方提供的文件名永远不参与磁盘路径**；文件名只作为
  展示名存库并进 `Content-Disposition`，写入前会去掉目录、`..`、控制字符与保留符号，
  空名回落为 `artifact`。
- 写入先落 `<artifact>.part` 再原子改名，边写边算 SHA-256；`byte_size` 与
  `checksum_sha256` 随行存储。
- 只按 ID 查找：`GET /v1/artifacts/{artifact_id}/content` 先做鉴权与租户/归属校验，
  再流式输出，不使用签名 URL。
- 过期（7 天）返回 `410 artifact.expired`；未知或跨租户一律 `404 artifact.not_found`。
  过期时**保留行、删除字节**，正是为了让 410 与 404 可区分。
- 失败或取消的 attempt 的产物行与文件一起删除（终态写入之前删除，删除失败按 error
  级别记账）。

## 6. 暂存输入（导入）

导入的原始文件先落在 `<ARTIFACT_DIR>/staging/<tenant>/<upload_id>.csv`，任务参数只
持有 `file_path`。这份字节的生命周期由**任务终态**驱动，而不是 handler 的 `defer`：

| 终态 | 暂存文件 | 说明 |
|---|---|---|
| `succeeded` | 立即删除 | 文件已被消费 |
| `cancelled` | 立即删除 | 不会重跑 |
| `failed` | 保留到 `stagingTTL`（24h） | `POST /v1/jobs/{id}/retry` 沿用同一份参数 |
| 租约丢失的 attempt | 不删除 | 新 attempt 会重跑同一份输入 |
| 排队中被取消（没有 attempt） | 保留到 24h 清扫 | 没有执行就没有终态可以驱动 |

机制：handler 用 `run.KeepStaging(staging)` 把暂存输入交给框架；框架在**终态写入成功
之后**调用 `Staging.Release(ctx, outcome)`。租约丢失的 attempt 写不了终态，因此也不会
碰暂存文件。`sweepStaging` 是最后一道兜底：每次上传开始时删除 24h 前的残留。

`retry` 前会校验 `file_path` 仍在 staging 根内且存在，并把 mtime 刷新（给新 attempt
一个完整的 24h 窗口）；文件已不在时返回 `409 job.not_retryable`，`details.reason` 为
`staged_file_missing`，提示重新上传。

## 7. 产物过期

产物过期是**一步**：删字节与打 `deleted_at` 在同一个事务里。删字节失败（文件被占用、
权限变化、NFS 抖动）时事务回滚，`deleted_at` 保持 NULL，下一次扫描重试；行在这期间
仍然是 410（`expires_at` 已过），下载窗口不会重新打开。只有成功的那次扫描才写
`artifact.expire` / `export.expire` 审计。

## 8. 取消与重试

- 取消 `pending`：立即 `cancelled`。
- 取消 `running`：先确认**本进程持有这次 attempt**（否则直接 `409 job.not_cancellable`，
  不写库），再取消 handler 的 context，最后才把 `phase` 写成 `cancelling`（这条 UPDATE
  也带 owner 条件）。handler 必须在检查点退出并回滚自己的事务，worker 随后才把状态置为
  `cancelled`。`phase = cancelling` 只由任务读端点消费（客户端用它显示「正在停止」）。
- 重试：只允许 `failed` 且 `attempt < max_attempts`，返回**新任务**（新 id，`attempt` 从原记录
  继承，下次执行时 +1），原记录保持 `failed` 不动；否则 `409 job.not_retryable`。
  任务类型可以在装配期注册 `RetryGuard` 校验输入是否还在（导入的暂存文件见 §6）。

## 9. 配置与审计

| 键 / 环境变量 | 默认 | 作用 |
|---|---|---|
| `jobs.workers` | 2 | 进程内 worker 数（启动时读取） |
| `jobs.tenant_concurrency` | 1 | 单租户并发任务数 |
| `limit.import_file_bytes` | 50 MiB | multipart 导入单文件上限（导入切片读取） |
| `ARTIFACT_DIR` | `./data/artifacts` | 产物根目录（进程环境变量） |

审计动作（`audit.DefaultRegistry`）：`job.submit`、`job.succeed`、`job.fail`、`job.cancel`、
`artifact.expire`。它们由后台 worker 与维护扫描写入，没有请求上下文，因此声明
`AllowSystem: true`；租户与操作者取自任务行本身，`request_id` 取任务 id。

## 10. 运维

- 任务卡在 `running` 超过一个租约：等下一次维护扫描，或手动触发一次扫描；看
  `worker_id`/`lease_until` 判断是哪个进程、何时续约过。
- 磁盘增长：确认产物过期扫描在跑（`artifact.expire` 审计应持续出现）。日志里出现
  `failed to remove an expired artifact file; the next sweep retries` 说明删字节失败，
  该行还没有关闭下载窗口，下一次扫描会重试；持续出现需要检查文件占用与权限。
- 想立刻重跑一次失败任务：`POST /v1/jobs/{job_id}/retry`，不要改库。导入类任务要求暂存
  文件仍在（失败后 24h 内）；否则先重新上传。
- 多实例部署（M2 之外）：当前租约与取消依赖「同一进程」，跨实例需要共享发布者与分布式
  队列；本里程碑不提供。

## 已消除的窗口：进度写入曾会盖掉 `cancelling`

任务在取消请求之后、真正退出之前若仍调用 `run.Progress`，旧实现的那条 `UPDATE jobs … WHERE ownedRunning`
会把 `phase` 覆盖回进度阶段，长收尾任务对外就看不到「取消中」。ADR-0015 决定 6 消掉了这个窗口：
`setProgress` 现在写成 `progress=$3, phase = CASE WHEN phase='cancelling' THEN phase ELSE $4 END`，
**进度照写、`phase` 让位给已落库的取消请求**。影响 0 行仍然只有一个含义——这一行不再属于本 worker（丢租约）——
不能把「phase 被保留」当成丢租约，否则一次正常取消会被误报成租约丢失。长收尾任务因此可以继续上报进度，
而对外的 `phase` 一直是 `cancelling`，直到 worker 写入终态；`internal/platform/jobs/worker_test.go` 的
`TestProgressKeepsTheCancellingPhase` 守着这条规则。

取消与终态的另一个窗口保持现状，而且它是有意的取舍而不是缺陷：`cancelJob` 的 200 响应是对同一行的回读，
worker 的终态写若抢在 `markCancelling` 之前提交，owner 谓词就会命中 0 行，接口返回 `409 job.not_cancellable`，
调用方按「已经结束」处理。表级恢复的 `TestTableRestoreJobCanBeCancelledWhileRunning` 明确容忍这个 409，
实现不得为了「取消必回 200」去掉这段容忍。
