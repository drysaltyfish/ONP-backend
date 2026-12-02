# 持久化与事务约定

本文件记录 refactor-02（数据库事务与错误映射）与 refactor-05（构造默认值与审计助手）定下的长期约定。新增 store / service 前先读完。

## 1. 事务入口

- 生产代码只有一个事务骨架：`db.InTx(ctx, pool, pgx.TxOptions{...}, fn)`（`internal/platform/db`）。
- `pgx.TxOptions` 直接用 pgx 的类型：零值即默认隔离级别；`FOR UPDATE`、`RepeatableRead`、`ReadOnly` 等差异留在调用点，helper 不猜。
- `defer` 保证函数返回错误或 panic 时回滚，**不 recover**：错误永远向上传播。
- `platform/db/migrate.go` 用连接自身的事务，不走 `InTx`。

## 2. 错误分类

- 单行读取：`db.One(resource, value, err)`。优先级固定为 nil→值、`*errs.Error` 原样透传、`pgx.ErrNoRows`→404 `resource.not_found`、其余交给 `db.Classify`（500 `internal.error`，保留 cause）。
- 无值读取：`db.Classify(err)` 只回答「这是什么错误」，不产生值。列表读、计数、DML 与事务结果用它——一次集合读没有「这一行」可以找不到，所以 `pgx.ErrNoRows` 在这里是 500 而不是 404。
- `db.One` 只用于真正的单行读取（`QueryRow(...).Scan(...)`）。不拿占位值（`Type{}`、`[]string{}`、计数变量）借用它的分类能力：那会把一次失败的集合读标成 `resource.not_found`，信封里的 resource 还指向一个没读的资源。门禁 `db-one-single-row` 按「丢掉返回值」这一判据数这类用法，只减不增。
- 列表扫描：`db.Collect(rows, scan)` 负责 `rows.Err()` 与 scan 失败；**不 Close rows**，调用方仍 `defer rows.Close()`。
- 并发写冲突：`db.UniqueViolation(err)` 只负责取出约束名；约束名到业务错误码的映射留在各切片（那是领域知识）。
- 字段/行拒绝码是规格码，不是各切片的私有文案：`policy.FieldForbidden(fields)` 与 `policy.RowForbidden()` 是唯一产地，消费包只传数据不拼码。

## 3. 服务端错误的具名构造

`internal.error`（500）只有四个构造，名字就是来源，门禁 `errs-internal-budget` 按名字检查：

| 构造 | 来源 |
|---|---|
| `errs.IO(err)` | 文件/文件系统故障 |
| `errs.Codec(err)` | 编码/解码故障（json、xlsx、csv） |
| `errs.Port(err)` | 端口（跨切片接口）调用失败 |
| `errs.Internal(err)` | 数据库与其他未预期的进程内故障 |

四个构造共用同一信封（`internal.error` / 500 / `internal server error`），差异只在来源。客户端看到的永远是同一句话，原因只进 cause：`Error` 保留 cause 并实现 `Unwrap()`，写出点 `errs.LogWrite` 对渲染为 5xx 的 typed 错误记 code / status / cause——没有这条链，线上 500 只是一个状态码。

数据库来源的错误一律经 `db.One` / `db.Classify` / `db.Collect` / `db.InTx` 归类，**不得**再手写 `errs.Internal(err)`；新增一个非数据库来源时用具名构造，不再往 `errs.Internal` 上堆。`errs.Internal(` 的总数是 ratchet，只能下降。

手写 `errs.New("internal.error", …)` 只允许出现在门禁 `RAW_INTERNAL_ERROR_SOURCES` 登记的、属于其他票的文件里；登记表只减不增。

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

## 8. 后置绑定：什么时候允许「运行期判空」

判定顺序（refactor-07 票 08 + 票 39 的结论）：

1. **能进构造函数的，一律进构造函数**：`New(Deps) (*Service, error)`，缺项在构造期返回点名错误，`app.Build` 原样上抛。票 39 实测那 14 处 `is not configured` 全是构造输入，**没有一处是真环**；把它们留在调用点等于「每个请求重复验证一个只可能在装配期出错的前提」。
2. **只有真环才允许 `Bind*` + `Ready()`**：目前只有两处真环 —— `records→collab`（发布者）与 `records→link`（字段校验器）。它们由 `BindPublisher`/`BindFieldValidator` 后置绑定，`records.Ready()` 在 `app.Build` 末尾统一校验。
3. **`Ready()` 只回答「装配是否完整」**，不回答「依赖是否健康」；健康检查不要塞进来。
4. **运行期判空只在有正确默认值时合法**：可选的广播 sink、缺席即取协议上限的 config、零值即「原样返回」的 decorator，以及按写会话准备的 relations/fieldCheck/summary。这些不是装配检查，不要给它们套 `Ready()`。
5. **不得用 `//nolint` 或 `errNotConfigured` 之类的统一 helper 掩盖**：`grep -rn 'is not configured' internal/` 应只剩热配置文案（`platform/jobs` 的两处），不是服务守卫。