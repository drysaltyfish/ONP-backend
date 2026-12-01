# 异步任务与产物存储

导入、导出、审计异步导出、表级恢复、搜索重建都跑在同一个任务基座上：一张 `jobs`
表、一张 `job_artifacts` 表、一个带租约的 worker 池，以及本地磁盘上的产物目录。
本文件写清状态机、租约、产物路径、过期与运维动作。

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

终态是最终状态：**不回到 pending**。重试会新建一条任务记录（见 §5），因此一条记录
始终对应一次执行，历史不会被改写。非法迁移在 Go 侧（`canTransition`）与 SQL 侧
（`UPDATE ... WHERE status = <期望源状态>`）同时被拒绝。

`attempt` 是**已执行次数**：认领时 +1，所以新任务第一次执行后为 1。

## 3. worker 与租约

- worker 池在 `app.Build` 装配、由组合根 `Start`/`Close`，默认 2 个（`jobs.workers`）。
- 单租户并发默认 1（`jobs.tenant_concurrency`）：一个租户的批量导入不会占满线程池。
  认领时用事务级 advisory lock 锁住租户，避免两个 worker 同时把同一租户的并发抬到 2。
- 认领写 `lease_until = now + 30s`；worker 每 10s 续约一次。续约失败（行不再属于自己）
  说明租约已被回收，该 attempt 立即停止并丢弃结果。
- 维护扫描每 30s 跑一次 `Expire`：
  1. 租约过期的 `running`：`attempt < max_attempts` 则重排为 pending（下次认领 attempt+1），
     否则置 `failed`（`error.code = job.lease_expired`）。
  2. `pending` 且超过 `expires_at`：置 `expired`。
  3. 产物超过 7 天：打 `deleted_at`、删除磁盘文件、写 `artifact.expire` 审计。
  4. 终态任务超过 30 天：删除任务记录（产物行级联删除，残留文件一并清理）。

进程正常关闭时，正在执行的任务**故意留在 running**：租约到期后由下一个进程回收，
这与 worker 崩溃是同一条路径。

## 4. 产物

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

## 5. 取消与重试

- 取消 `pending`：立即 `cancelled`。
- 取消 `running`：登记 `phase = cancelling` 并取消 handler 的 context；handler 必须在检查点
  退出并回滚自己的事务，worker 随后才把状态置为 `cancelled`。若该任务不在本进程执行
  （例如上一个进程崩了、租约还没回收），返回 `409 job.not_cancellable`。
- 重试：只允许 `failed` 且 `attempt < max_attempts`，返回**新任务**（新 id，`attempt` 从原记录
  继承，下次执行时 +1），原记录保持 `failed` 不动；否则 `409 job.not_retryable`。

## 6. 配置与审计

| 键 / 环境变量 | 默认 | 作用 |
|---|---|---|
| `jobs.workers` | 2 | 进程内 worker 数（启动时读取） |
| `jobs.tenant_concurrency` | 1 | 单租户并发任务数 |
| `limit.import_file_bytes` | 50 MiB | multipart 导入单文件上限（导入切片读取） |
| `ARTIFACT_DIR` | `./data/artifacts` | 产物根目录（进程环境变量） |

审计动作（`audit.DefaultRegistry`）：`job.submit`、`job.succeed`、`job.fail`、`job.cancel`、
`artifact.expire`。它们由后台 worker 与维护扫描写入，没有请求上下文，因此声明
`AllowSystem: true`；租户与操作者取自任务行本身。

## 7. 运维

- 任务卡在 `running` 超过一个租约：等下一次维护扫描，或手动触发一次扫描；看
  `worker_id`/`lease_until` 判断是哪个进程、何时续约过。
- 磁盘增长：确认产物过期扫描在跑（`artifact.expire` 审计应持续出现）；`deleted_at` 非空但
  文件仍在说明删除失败，日志里有告警。
- 想立刻重跑一次失败任务：`POST /v1/jobs/{job_id}/retry`，不要改库。
- 多实例部署（M2 之外）：当前租约与取消依赖「同一进程」，跨实例需要共享发布者与分布式
  队列；本里程碑不提供。
