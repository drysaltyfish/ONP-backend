# 审计与告警

工单 05 的落库实现。`internal/audit` 提供两个端口的数据库版本：

- `ports.AuditSink`：`Service.Record(ctx, tx, ev)` 在**调用方事务**内追加 `audit_logs`。
- `ports.AlertSink`：`Service.Emit(ctx, ev)` 投递到进程内有界队列（1024），由消费协程批量聚合写入 `alerts`；队列满时丢弃并计数、只写日志，绝不阻塞请求。

## 接线

`internal/app/app.go` 的 `Run` 需要把默认的 `ports.LogAudit` / `ports.LogAlert` 替换为 `audit.Service`，并把它的 `Mount` 与身份切片组合。当前工单不允许改 `app.go`，root 统一接线时按下面执行：

```go
auditSvc := audit.New(audit.Deps{
	Pool: pool, Log: log, Clock: clock.System{}, IDs: idgen.NewULID(),
	Retention: cfgService, // 见下；nil 时默认 180 天
})
auditSvc.Start(ctx) // 告警消费协程 + 每日保留期清理
defer auditSvc.Close()

ident := identity.New(identity.Deps{... Audit: auditSvc, ...})

srv := server.New(server.Deps{
	...,
	Audit: auditSvc,
	Alert: auditSvc,
	Mount: func(v1 chi.Router) {
		ident.Mount(v1)
		auditSvc.Mount(v1)
	},
})
```

- 同一个 `*audit.Service` 同时实现两个端口，根组合直接传给 `server.Deps.Audit` 与 `server.Deps.Alert`。
- `Start` 幂等；不在 `Start` 时 `Emit` 仍会入队，`Close` 会同步 flush。
- 启动顺序：迁移 → `audit.New` → `Start` → 其余切片。迁移失败时不要启动审计服务（`readyz` 已 503）。

### 保留期

```go
type RetentionProvider interface { AuditRetentionDays() int }
```

工单 04 的配置服务实现该方法（键 `audit.retention_days`，默认 180）；未注入或返回 ≤0 时取 180。
`Start` 启动 24 小时任务：按 `created_at < now()-retention` 分批调用 `audit_purge_before(cutoff, batch)`（默认每批 1000），记录删除条数与批次数；失败写 error 日志并发 `audit.cleanup_failed` 告警。

### 告警来源

来源字符串集中在 `internal/audit/alerts.go` 注册，新增来源必须在该表登记，否则写入时降级为 `unclassified` 并记 warn：

| 常量 | 值 | 含义 |
|---|---|---|
| `SourceInternal500` | `internal.error` | 未分类 500 / panic 恢复 |
| `SourceDBWrite` | `db.write_failed` | 数据库写入失败 |
| `SourceMigration` | `migration` | 迁移失败 |
| `SourceConfigNotify` | `config.notify_failed` | 配置通知失败 |
| `SourceAuthzCache` | `authz.cache_rebuild_failed` | 授权缓存重建失败 |
| `SourceCollabQueue` | `collab.pending_overflow` | 协同待发队列溢出 |
| `SourceAuditCleanup` | `audit.cleanup_failed` | 审计清理失败 |
| `SourceAuditWrite` | `audit.write_failed` | 审计写入失败 |
| `SourceUnclassified` | `unclassified` | 未注册来源的兜底 |

级别只接受 `warning` / `error` / `critical`，其他值按 `error` 处理。聚合键为“租户 + 级别 + 来源 + 摘要指纹 + 5 分钟时间桶”；租户维度是有意扩展，避免跨租户告警合并后泄露。

## 存储与不变式

- `audit_logs` 只追加：触发器拒绝 `UPDATE`、`DELETE`、`TRUNCATE`。唯一例外是 `audit_purge_before(cutoff, batch)`，它在函数内部以 `set_config('onp.audit_purge','on',true)` 打开会话级开关、删除一批后立刻复位并返回条数。
- 前值/后值按审计动作注册表（`actions.go`）裁剪，只保留可解释字段；`password`、`token`、`authorization` 等键在任何动作下都会被剥离。

### 配置类动作的前后值形状

`config.write` / `config.update` / `config.rollback` 的 `Before` / `After` 是**元数据形状**，
不是「配置键 → 值」的扁平 map。一次把 `limit.batch_size` 从 500 改成 300 的写入落库为：

```json
{
  "scope": "tenant",
  "scope_id": "tenant-1",
  "changed_keys": ["limit.batch_size"],
  "version": 12,
  "details": {"limit.batch_size": 300}
}
```

- `before_summary.details` 是该次写入**之前**的值，`after_summary.details` 是**之后**的值。
  新增键的旧值、被删除键的新值都是 `null`（JSON null），不是「没有这个键」。
- `changed_keys` 只列本批次真正变化的键（升序），与 `details` 的键集合一致；
  `version` 是这次写入新建的版本号，指向 `config_versions` 的同一行事实。
  回滚（`config.rollback`）同形：`details` 是回滚真正改变的键，`version` 是新版本，
  不是被回滚到的目标版本。
- 具体键值放在 `details` 里而不是顶层，是为了让动作白名单继续只放行固定元数据名：
  白名单外的顶层键（含 `password` / `token` / `authorization` 等敏感键）照旧被
  `summarizeValue` 丢弃，白名单本身不因配置键动态变化而失效。
  `details` 的成员只会是配置注册表里的键（`limit.*`、`collab.*`、`audit.*`、`feature.*`），
  都是带点的名字，不会与 `sensitiveKeys` 的扁平名字（`password`、`body`…）冲突。
- 写了一批「值没变」的请求时（`changed_keys` 为 `[]`、`details` 为 `{}`），摘要列仍然写入
  scope 元数据，不再退化成 NULL；读取侧按「`details` 可能为空」处理即可。
- `Record` 失败时返回错误并发 `audit.write_failed` 告警，调用方必须回滚业务事务；审计与业务写入因此同生共死。
- 触发器与清理函数是**纵深防御**，不是唯一边界：生产应使用独立的迁移账号与应用账号，应用账号不应持有 DDL 或直接执行任意 SQL 的权限。任何能执行 SQL 的账号都可以设置 `onp.audit_purge`，因此该账号必须与只读/审计查询账号分离。
- `alerts` 唯一键为 `(tenant_key, fingerprint, window_start)`；`ON CONFLICT` 递增 `event_count` 并更新 first/last seen，因此多实例并发写入不会产生重复行。

## 管理端点（挂在 `/v1` 下）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/admin/audit` | 过滤 `actor_id/resource_type/action/tenant_id/from/to`；分页见下 |
| GET | `/admin/audit/export` | 同步 CSV，上限 10 万行 / 64 MB，超出 422 `limit.export_too_large`；导出本身写一条 `audit.export` |
| GET | `/admin/alerts` | 过滤 `level/source/acknowledged/tenant_id/from/to`；分页见下 |
| POST | `/admin/alerts/{alert_id}:ack` | 204；重复确认幂等并保留首次确认人 |
| POST | `/admin/audit/exports` | 异步导出（202 + 任务），产物 CSV，见下节 |


### 异步导出（F-PLT-005）

同步导出适合查看，异步导出适合**超出同步上限**的量：`POST /v1/admin/audit/exports`
提交一个 `audit_export` 任务，返回 `202 + Job`，产物是同一套过滤条件下的 CSV，
由 `GET /v1/artifacts/{artifact_id}/content` 下载（7 天窗口，过期 410）。

- 请求体是同步导出的同名过滤条件：`tenant_id`（仅平台管理员可跨租户）、`actor_id`、
  `resource_type`、`action`、`from`、`to`。
- 过滤条件在**提交时**按调用者身份定型并写入任务参数；worker 只重读已授权的过滤条件，
  因此租户管理员无法通过任务参数扩大范围。非管理员 403 `scope.insufficient`。
- 导出按已写行数推进进度（每 1,000 行一次），CSV 写到临时文件后一次性登记为任务产物，
  失败或取消不会留下可下载的半成品。
- 导出本身与同步导出一样写一条 `audit.export` 审计；任务的提交与终态另有
  `job.submit` / `job.succeed` / `job.fail`。

访问只按作用域判定：`platform_admin` 可跨租户，`tenant_admin` 只能读/确认本租户，其他作用域返回 403 `scope.insufficient`。租户管理员显式传其他 `tenant_id` 同样 403。

### 分页

`GET /admin/audit` 与 `GET /admin/alerts` 都支持两种形态（规格标注 `x-pagination: both`），
请求二选一，没有优先级：

- `?offset=&limit=`：offset 页，返回 `total`。
- `?cursor=&limit=`：键集页，按 `(created_at, id)` 翻页，返回 `next_cursor`，不返回 `total`。
- 同时给 `offset` 与 `cursor` 返回 422 `validation.invalid`。
- 游标由 `internal/platform/pagination.Codec` 做 HMAC-SHA256 签名，密钥与记录查询游标同源
  （`CURSOR_SECRET`）；篡改、版本不符、形状非法一律 422 `validation.invalid`。
- **破坏性变更（一次）**：旧的无签名 base64 游标不再被接受，携带者收到 422
  `validation.invalid`，需要从第一页重新开始。旧游标可被客户端改写时间戳与 ID（跳过或重复
  任意行），因此不留兼容分支。

## 已知限制

- 身份切片当前的 `auditEvent` 助手只记录审计失败日志、不向上返回错误（02 的既有实现），因此“审计失败→业务回滚”在身份写入路径上尚未端到端生效；本工单在端口与事务层验证了该行为（故障注入测试），root 接线时若要求端到端回滚需由 02/12 调整该助手。
- `auth.login` / `auth.login_failed` 已在动作注册表登记，但 02 的登录路径目前只写 `login_attempts`，尚未调用审计端口；补齐属于 02 范围。
- 告警确认只写 `acknowledged_at/by`，不额外产生审计；告警上下文原样入库（调用方不得放入机密值）。
- 队列、告警消费与每日清理均为进程内单实例语义；多实例下各自消费并依赖唯一键去重。
- 未挂载异步导出、审计可视化与按字段差异高亮（M2 及 UI 范围）。
