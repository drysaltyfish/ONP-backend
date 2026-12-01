# 持久化与事务约定

本文件记录 refactor-02（数据库事务与错误映射）与 refactor-05（构造默认值与审计助手）定下的长期约定。新增 store / service 前先读完。

## 1. 事务入口

- 生产代码只有一个事务骨架：`db.InTx(ctx, pool, pgx.TxOptions{...}, fn)`（`internal/platform/db`）。
- `pgx.TxOptions` 直接用 pgx 的类型：零值即默认隔离级别；`FOR UPDATE`、`RepeatableRead`、`ReadOnly` 等差异留在调用点，helper 不猜。
- `defer` 保证函数返回错误或 panic 时回滚，**不 recover**：错误永远向上传播。
- `platform/db/migrate.go` 用连接自身的事务，不走 `InTx`。

## 2. 错误分类

- 单行读取：`db.One(resource, value, err)`，优先级固定为 nil→值、`*errs.Error` 原样透传、`pgx.ErrNoRows`→404 `resource.not_found`、其余→500 `internal.error`。
- 列表扫描：`db.Collect(rows, scan)` 负责 `rows.Err()` 与 scan 失败；**不 Close rows**，调用方仍 `defer rows.Close()`。
- 并发写冲突：`db.UniqueViolation(err)` 只负责取出约束名；约束名到业务错误码的映射留在各切片（那是领域知识）。

## 3. `errs.Internal` 白名单

数据库来源的错误一律经 `db.One` / `db.Collect` / `db.InTx` 归类，**不得**再手写 `errs.Internal(err)`。

只允许非数据库来源保留：文件 IO、json 编解码、time 解析、crypto/bcrypt、端口调用（跨切片接口）与 `db` 包自身的分类器。白名单只减不增；新增一条要在本文件登记来源。

## 4. 构造默认值

- `clock.Or(c)`、`idgen.Or(g)`、`ports.AuditOr(sink, log)`、`ports.AlertOr(sink, log)` 提供有分支的默认实现；服务的 `New(Deps)` 用它们，不各自复制 `if x == nil`。
- 没有可用默认的依赖不套 `Or`：`identity.Deps.Signer` 是签名密钥，`identity.New` 在构造期直接失败（装配期 fail fast），把 nil 藏到请求期等于把装配错误变成 500。
- `slog.Default()` 的默认保留内联，不为它建包。
- 默认实现不变：clock 是 System、ids 是 ULID、audit 是 LogAudit、alert 是 LogAlert。

## 5. 审计写入

- 审计与业务**同事务**：调用点用 `ports.Auditor.Record(ctx, tx, ev)`，它补齐 TenantID/ActorID/RequestID/At 后交给 sink。
- 审计失败必须让业务回滚：`Record` 原样返回 sink 错误，调用点不得降级为只记日志。
- `AuditEvent` 字面构造保留在各调用点（action/resource/before/after 是业务语义，不合并）。
- 平台作用域（无租户）的 action 必须在 `audit.DefaultRegistry` 里声明 `AllowSystem: true`，否则该写入会因自己的审计条目回滚。

## 6. 当前状态

- 事务骨架、错误映射、`Querier` 类型、唯一约束判定已收敛；生产代码中 `tx.Rollback` 只剩 `db.InTx` 内部与 `migrate.go`。
- 测试文件里的显式事务是调用方事务（并发快照、回滚语义用例），不属于生产骨架。

## 7. 快照读

- 快照读（`query.SnapshotPage` / `query.Snapshot`）在调用方的 `REPEATABLE READ` 事务里读页，
  但**读上下文（`records.ReadScope`）必须在事务外解析一次**，再把 scope 传进去：
  调用方先 `query.PrepareSnapshot(ctx, table)`，然后 `db.InTx` 里只调 `SnapshotPage(ctx, tx, scope, req)`。
- 原因：解析读上下文要读表、读字段、查一次判定，每条读语句各占一个池连接。已经持有一个事务连接时
  再要连接，等于「一个补齐会话占两个连接」；并发接近池容量时全部互相等待（票 24 的 P2）。
- 这与写路径的既有约定同源（`records` 在事务外解析授权，见 `records/session.go`）：
  **不要在事务里发起第二条池查询**。新增读事务入口时照此形状办。
