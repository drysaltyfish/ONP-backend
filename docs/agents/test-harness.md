# 测试装配约定（Stack）

本文件记录 refactor-03 定下的测试装配契约。实现位于 `internal/testutil`（`stack.go`、`seed.go`）；改动契约先改本文。

## 1. 装配来源

- 服务装配只有一个来源：`app.Build(ctx, app.Deps) (*app.Runtime, error)`。测试调同一个函数，禁止在测试里重写构造链。
- `Build` 只装配服务，不组装路由。测试用 `server.New` 组路由，中间件链与生产一致（含限流），后台循环（bus、audit、config）也随之启动。
- 认证差异落在 `server.New` 的 Authenticator 参数上，不落在路由或中间件上。

## 2. Stack

- `testutil.NewStack(t)` 提供 `Pool`、`Runtime`、`Server`、`Client()`；所有清理走 `t.Cleanup`。构造器不能叫 `Stack`：Go 同一包不允许同名类型与函数。
- 测试认证默认用 `X-Test-Tenant` 适配器：`X-Test-Tenant` 取租户 ID（或 `tenant:user`），`X-Test-User`/`X-Test-Scopes`/`X-Test-Request` 依次细化；请求经生产认证中间件，缺凭据仍返回 401。
- 适配器只接受合成令牌（`xtest:` 前缀），其余令牌交给真实 `identity.Authenticator`，因此 `NewStack` 上的真实会话同样可用。
- 需要真实令牌的用例用 `Stack.LoginAs(userID)`：走 `POST /v1/auth/login`，返回带 Bearer 的客户端。租户用户若密码未知，先重置为 `DefaultPassword` 再登录；无租户的平台管理员直接用 `DefaultPassword` 登录，所以它必须用该密码 bootstrap。
- `testutil.NewStackWith(tb, StackOptions)` 是同一个装配的显式 seam 入口；`NewStack(t)` 等价于 `NewStackWith(t, StackOptions{})`，两者都委托内部 `newStack`，装配只有一份。
- `StackOptions` 的三个 seam 都是**构造期**输入，`app.Build` 之后无法替换：`Clock` 固定所有服务看到的时间（审计窗口、保留期、模拟跨月的记录版本），`Log` 接收服务日志（审计脱敏、未索引排序降级等断言），`KeepAuditIdle` 暂停审计消费者与保留循环，让测试自己驱动告警队列（`FlushAlerts`）。`app.Deps` 虽然带 `Clock`/`Log`，但 `NewStack` 的公开入口不透出它们，所以需要这个变体入口，而不是另写一份装配。
- **显式豁免（当前状态）**：`identity` 的 harness 直接从 `identity.New` + `server.New` 装配，不套 `Stack`。它需要在同一数据库上替换审计 sink（故障注入）、使用 `FastPasswordHasher`、固定时钟，并用 `withSink` 重建 HTTP 面；这些差异都发生在构造期，共享 Stack 无法表达。豁免范围仅限该包，新增测试仍应优先用 `Stack`。
- **显式豁免（当前状态）**：`audit` 的 `useServiceVariant` 在同一数据库上再建一个 `audit.New`，并用固定调用方直接挂 `Routes()`。导出上限、告警队列容量、保留策略与清理批量是 `audit.Deps` 的构造期选项，`app.Build` 不暴露；它是变体服务器，不是第二份装配根。

## 3. Seed 与懒建作用域

- `Stack.Seed()` 每次返回**新** Seed 实例。懒建的默认租户只缓存于该实例，措辞是「本次 seed 会话的默认租户」。
- 隔离优先：跨 Seed 会话不共享任何数据；要共享或新建，显式调 `NewTenant()` / `NewApp()`。
- `TenantRef.App()` 的懒建缓存挂在 TenantRef 上，规则同上。
- 租户经 `Identity.CreateTenant` 创建（平台管理员作用域 + 默认密码），随后用 `ListUsers` 取回管理员用户 ID；app 经 `Data.CreateApp` 创建，因此自带默认表、字段、系统角色与 owner 绑定。

## 4. 延迟 materialize

- `AppRef.Table(extra...)` 与 `AppRef.NewTable(fields...)` 实现相同：builder 默认字段集为空，两者只差语义命名（`Table` 读作「生产默认 + extra」，`NewTable` 读作「完全自定义」）。生产 `CreateTable` 仍会建立主字段与四个系统字段。`TableRef.Field(spec)` 在 materialize 前可继续追加。
- 首次消费（`TableID()`、`View()`、`Record()`）时建表：走生产 `CreateTable`。`TableID` 是方法而不是字段，因为字段读取无法触发建表。
- materialize 之后再调 `Field()` 是编程错误，直接 `t.Fatalf`。
- `extra` 只追加不覆盖；要完全自定义字段集用 `AppRef.NewTable(fields...)`（不注入任何 builder 默认字段，生产主字段与系统字段仍由 `CreateTable` 建立）。
- `Table()` 新建一张表，app 自身由 `CreateApp` 建出的默认表（`数据表`）保持存在；测试要断言默认表时自行 `ListTables`。

## 5. 错误与默认值

- 每个 builder 方法 `t.Helper()` 开头，失败即 `t.Fatalf`，不累积 error，不静默吞错。
- `Record(values)` 立即走 `records.CreateRecord`，类型/必填/唯一/序号错误当场暴露。key 可写字段名（materialize 前即可用）或字段 ID（materialize 后可用），builder 统一翻译成字段 ID。
- 默认值全部来自生产代码路径：`Table` 走 CreateTable（主字段 + 系统字段），`View` 走 view hook（表格 / grid / public / 全字段可见 / 无宽度 / RowHeight=short / 无 filter 无 sort），`Record` 走 CreateRecord。
- `View(opts...)` 覆盖默认视图：name/filter/sort/fields 走生产 `views.Update`；visibility 无法用 update 表达，改用 `views.Create` 新建一张视图（默认 public 视图保留）。`ViewOpt` 里的字段引用同样可写字段名或字段 ID。
- 每个 table 的 `View()` 只解析一次，之后再传 `ViewOpt` 是编程错误。

## 6. 叶子节点

`FieldRef` 与 `RecordRef` 是终点，不再挂子方法；`ViewRef` 内嵌持久化的 `views.View`，可直接断言 name/visibility/config。父指针不导出，外部不能手工拼 Ref。

## 7. 体量与构造点的度量（ratchet）

度量由 `go run ./scripts/harnessmetrics` 给出，CI 在 `test` 作业里执行；本地用 `make harness`。度量口径固定在这里，改口径必须同时改脚本与本文件。

### 指标定义

| 指标 | 定义 | 门槛 |
|---|---|---|
| support | 共享 harness 文件（`*harness*_test.go`）里顶层的非测试声明：不是 Test/Benchmark/Example/Fuzz 的函数 + 类型声明。测试函数体、表驱动数据、fixture/golden、benchmark 用例不计入。 | 目标 ≤60 KiB；当前 ratchet 基线 101,356 B，只降不升 |
| harness files | 共享 harness 文件的全部字节（旧的 120KB 口径） | 只报告，不设门槛 |
| test assets | 全部 `*_test.go` 字节 | 只报告，不设硬上限 |
| construction seams | 测试代码里 `audit.New` … `identity.New` 的调用点 | 每处必须带 `// seam: <理由>`（调用行或上一行）；未标注即「重复装配模式」，CI 直接失败；数量基线 28，只降不升 |

ratchet 初始化时的实测值：support=101,356 B、harness files=121,700 B、test assets=901,899 B、seams=28（0 处未标注）。

### 豁免清单（28 处）

`go run ./scripts/harnessmetrics -report` 逐行打印「文件:行 — 理由」；理由就写在代码里的 `// seam:` 注释中，改理由要同时改注释。当前分组：

- **变体实例（audit / configsvc / records / policy）**：`AlertQueueSize`、`ExportMaxRows`、`Retention`/`PurgeBatch`、`Publisher`、`Usage`、`CacheTTL`、Nop publisher 等构造期依赖 `app.Build` 不暴露；另外双实例用于验证热更新与跨实例缓存失效。位置见 `internal/{audit,configsvc,policy,records}/*_test.go` 的 `// seam:` 行。
- **benchmark 注入**：`*testing.B` 没有 Stack 入口（`configsvc/benchmark_test.go`、`policy/harness_test.go` 的 benchmark）。
- **identity 豁免（spec 保留）**：固定时钟、`FastPasswordHasher`、可失败审计 sink，见 `identity/harness_test.go`。
- **collab 豁免（spec D13/R5 保留）**：固定时钟、固定 signer、告警捕获与限额覆盖；WebSocket 连接生命周期不套 `Stack`，其服务装配同样是自定义链，见 `collab/harness_test.go`。

### 规则

1. 新增构造点必须写 `// seam: <理由>`，否则 CI 失败；脚本只认 `// seam:` 之后的文字，理由是给人看的。
2. support 与 seams 的基线只能下调；下调时同步 `scripts/harnessmetrics/main.go` 的常量，并在同一 commit 里说明删掉了哪段 harness 或哪个 seam。
3. `Stack`/`NewStackWith` 仍是默认入口；只有上面清单里的构造期差异才允许绕过。
4. 不通过删测试或放宽断言来达标；support 降到 60 KiB 之前，60 KiB 只是目标，ratchet 基线才是硬门槛。
