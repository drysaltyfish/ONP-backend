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
- `Record` 失败时返回错误并发 `audit.write_failed` 告警，调用方必须回滚业务事务；审计与业务写入因此同生共死。
- 触发器与清理函数是**纵深防御**，不是唯一边界：生产应使用独立的迁移账号与应用账号，应用账号不应持有 DDL 或直接执行任意 SQL 的权限。任何能执行 SQL 的账号都可以设置 `onp.audit_purge`，因此该账号必须与只读/审计查询账号分离。
- `alerts` 唯一键为 `(tenant_key, fingerprint, window_start)`；`ON CONFLICT` 递增 `event_count` 并更新 first/last seen，因此多实例并发写入不会产生重复行。

## 管理端点（挂在 `/v1` 下）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/admin/audit` | 过滤 `actor_id/resource_type/action/tenant_id/from/to`；`offset` 模式返回 `total`，否则返回 `next_cursor` |
| GET | `/admin/audit/export` | 同步 CSV，上限 10 万行 / 64 MB，超出 422 `limit.export_too_large`；导出本身写一条 `audit.export` |
| GET | `/admin/alerts` | 过滤 `level/source/acknowledged/tenant_id/from/to` |
| POST | `/admin/alerts/{alert_id}:ack` | 204；重复确认幂等并保留首次确认人 |
| POST | `/admin/audit/exports` | M1 不挂载，返回 404；异步版随 M2 任务框架回归 |

访问只按作用域判定：`platform_admin` 可跨租户，`tenant_admin` 只能读/确认本租户，其他作用域返回 403 `scope.insufficient`。租户管理员显式传其他 `tenant_id` 同样 403。

## 已知限制

- 身份切片当前的 `auditEvent` 助手只记录审计失败日志、不向上返回错误（02 的既有实现），因此“审计失败→业务回滚”在身份写入路径上尚未端到端生效；本工单在端口与事务层验证了该行为（故障注入测试），root 接线时若要求端到端回滚需由 02/12 调整该助手。
- `auth.login` / `auth.login_failed` 已在动作注册表登记，但 02 的登录路径目前只写 `login_attempts`，尚未调用审计端口；补齐属于 02 范围。
- 游标是不透明 base64，形状校验失败返回 422，但未做 HMAC 签名；01 的 HMAC 游标要求只覆盖记录查询游标。
- 告警确认只写 `acknowledged_at/by`，不额外产生审计；告警上下文原样入库（调用方不得放入机密值）。
- 队列、告警消费与每日清理均为进程内单实例语义；多实例下各自消费并依赖唯一键去重。
- 未挂载异步导出、审计可视化与按字段差异高亮（M2 及 UI 范围）。
