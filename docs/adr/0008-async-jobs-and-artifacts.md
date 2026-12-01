# 异步任务与产物存储是数据进出的唯一基座

状态：已采纳（M2，工单 01 / 14 / 15 / 16）

## 上下文

M1 的请求路径是同步的、JSON 的、有 1 MiB 体积上限和 30 秒超时：所有写请求走 RequireJSON，所有响应在请求线程内生成。而 M2 要交付 CSV/xlsx 导入（单文件上限 50 MiB）、按视图或筛选导出（可达十万行）、表级历史恢复与审计日志导出，这几件事都不可能在一次请求里诚实地完成——把 5 万行塞进一次请求，要么把超时时间改到不可运维，要么在失败时留下半份数据。

同时，「进度」「取消」「重试」「产物过期」这些语义不能各自发明：如果导入有自己的状态字段、导出有自己的临时文件约定、恢复任务又有第三套重试逻辑，运维就要同时理解三套状态机，而审计也无法用同一套动作族覆盖它们（spec §1.3、D6.1/D6.2）。

## 决定

1. **两张表承担全部异步产出。** `jobs` 记录任务（`type`、`status`、`params`、`progress`、`phase`、`attempt`、`max_attempts`、`worker_id`、`lease_until`、`error`、`result`、`expires_at`），`job_artifacts` 记录产物（`kind`、`filename`、`content_type`、`byte_size`、`checksum_sha256`、`storage_path`、`expires_at`、`deleted_at`）。导入、导出、表级恢复、搜索重建、审计异步导出都是同一张表里的一种 `type`，不再有第二种异步机制。
2. **状态机固定为 `pending → running → succeeded | failed | cancelled | expired`。** 终态不可再变；`POST /v1/jobs/{job_id}/cancel` 对 pending 直接置 `cancelled`、对 running 走协作式取消（worker 在检查点看到取消标记后放弃本次事务），对终态返回 409 `job.not_cancellable`；`POST /v1/jobs/{job_id}/retry` 只接受 `failed` 且 `attempt < max_attempts`，其余 409 `job.not_retryable`。
3. **租约而非心跳表。** worker 领取任务时写 `worker_id` + `lease_until`（默认 30 秒）并在执行期间续租；worker 崩溃后租约到期，维护循环把任务重新排入队列（`attempt+1`）或置 `failed`。这样「进程被杀」不会留下永久 `running` 的任务，也不需要外部队列。
4. **产物是文件，不是 blob，也不是签名 URL。** 产物落在 `ARTIFACT_DIR`（默认 `./data/artifacts`，见 [部署文档](../deployment.md)），路径为 `<tenant_id>/<job_id>/<artifact_id>`——三段全是服务端签发的 ID，调用方不能影响磁盘路径；文件名单独清洗后只用于 `Content-Disposition`。下载只有 `GET /v1/artifacts/{artifact_id}/content` 一个入口，Bearer 鉴权 + 租户/归属校验后流式返回，不签发有时效的 URL（那会引入第二套鉴权与撤销语义）。
5. **两条保留期，互不替代。** 产物 7 天（过期即 `artifact.expired` 410），任务记录 30 天；过期只影响下载，不影响任务读（`GET /v1/jobs/{id}` 仍 200，但 `download_url` 变空）。
6. **导入是异步的，但写入是单事务的。** `POST /v1/tables/{table_id}/imports` 先落任务并 202，worker 在**一个事务**里写完全部行；任何一行失败或任务被取消都整体回滚，因此「任务成功」与「数据已写入」是同一件事，不存在半份数据。
7. **默认并发保守。** `jobs.workers` 默认 2、`jobs.tenant_concurrency` 默认 1：单租户同时只有一个导入或恢复在写，避免 5 万行单事务与其它写操作互相锁等待。

## Consequences

- 导入/导出/恢复/重建共用一套状态、审计（`job.submit`/`job.succeed`/`job.fail`/`job.cancel`、`artifact.expire`）与 HTTP 面（`GET /v1/jobs/{id}`、cancel、retry、artifact 下载），新增一种异步能力只需要一个新的 `type` 与 worker 分支。
- 单实例限制仍然存在：worker 池在进程内，产物在本机磁盘。多实例部署需要共享任务队列与对象存储，这是 M2 之后的范围（见 [ARCHITECTURE.md](../../ARCHITECTURE.md) §9）。
- 由于产物按 `tenant/job/artifact` 隔离并带 `checksum_sha256`，运维可以在不动数据库的情况下判断磁盘上的文件是否完整；代价是需要在部署时把 `ARTIFACT_DIR` 放在持久卷上，并纳入备份策略。
- 任务记录 30 天后清理，产物 7 天后过期：超过 7 天再下载得到 410 而不是空文件，客户端不必区分「文件坏了」与「文件没了」。
- 取消语义按资源分别定义（导入回滚、导出删除产物、表级恢复回滚），因此「取消成功」不等于「什么都没发生」，具体效果写在各能力文档里，任务本身只承诺状态机。
