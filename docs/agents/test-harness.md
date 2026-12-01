# 测试装配约定（Stack）

本文件记录 refactor-03 定下的测试装配契约。实现位于 `internal/testutil`（`stack.go`、`seed.go`）；改动契约先改本文。

## 1. 装配来源

- 服务装配只有一个来源：`app.Build(ctx, app.Deps) (*app.Runtime, error)`。测试调同一个函数，禁止在测试里重写构造链。
- `Build` 只装配服务，不组装路由。HTTP 面只有一个组装点：`app.Serve(rt, cfg, log, authenticator)` —— 探针、中间件链（request id → recover → access log → timeout → body 默认 → 认证 → 限流 → 幂等）、公开路径与路由表都在这里。`app.Run` 与 `testutil` 都调它，测试只替换 authenticator，不复制中间件链。
- 后台循环由 `Runtime.Start(ctx)` / `Runtime.Close()` 成对管理：`Close` 收回 Build 创建的全部资源（Event Bus、audit 消费者、config reconciler、job worker、collab 会话），调用点不再各自 defer。各组件自带关闭守卫，未启动的图与重复 `Close` 都安全。

## 2. Stack

- `testutil.NewStack(t)` 提供 `Pool`、`Runtime`、`Server`、`Client()`；所有清理走 `t.Cleanup`，退出时只调一次 `Runtime.Close()`。构造器不能叫 `Stack`：Go 同一包不允许同名类型与函数。
- **Stack 只替换 authenticator，不复制中间件链**：`Server` 的 handler 由 `app.Serve` 产出。`X-Test-*` 是测试专用的凭据桥（把请求头翻译成合成 Bearer），挂在 `app.Serve` 产出的 handler 外层，不是第二份中间件链。后台循环仍由 Stack 自行启动，因为它们是构造期 seam：`KeepAuditIdle` 暂停 audit 消费者，job worker 由用例按需调 `Runtime.Jobs.Start`。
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

`-report` 只用于看数字（逐包 support 与每处 seam 的理由），门禁必须不带 `-report` 跑：带它时脚本吞掉 FAIL 的判定、仍然打印 OK 并以 0 退出。

### 指标定义

| 指标 | 定义 | 门槛 |
|---|---|---|
| support | 顶层非测试声明（不是 Test/Benchmark/Example/Fuzz 的函数 + 类型声明）里，**被同一个包中 ≥2 个其他测试文件引用的**那些。文件名不参与判断：声明写在 `harness_test.go` 还是 `fixtures_test.go` 都一样。声明处本身不算引用，只被自己文件用到的 helper 是局部细节；测试函数体、表驱动数据、fixture/golden、benchmark 用例不计入。 | 目标 ≤60 KiB；当前 ratchet 基线 **153,600 B**，只降不升 |
| harness files | 共享 harness 文件的全部字节（旧的 120KB 口径） | 只报告，不设门槛 |
| test assets | 全部 `*_test.go` 字节 | 只报告，不设硬上限 |
| construction seams | 测试代码里 `audit.New` … `identity.New` 的调用点 | 每处必须带 `// seam: <理由>`（调用行或上一行）；未标注即「重复装配模式」，CI 直接失败；数量基线 **30**，只降不升 |

ratchet 初始化时的实测值（M1）：support=101,356 B、harness files=121,700 B、test assets=901,899 B、seams=28（0 处未标注）。

### 重构票 29 改口径（2026-12-02）

旧口径按文件名挑文件（`strings.Contains(basename, "harness")`），于是
`git mv internal/x/harness_test.go internal/x/fixtures_test.go` 会让 support 骤降、
ratchet 静默放行；harnessmetrics 在集成分支上也没能守住（实测 support=156,048、
seams=31、2 处未标注）。票 29 改成与文件名解耦的引用口径：

| 指标 | 改口径后实测 | 基线 | 说明 |
|---|---|---|---|
| support | 113,208 B（并入集成分支后实测） | 153,600 B（不变） | 基线不改：门禁不能靠改口径变松（spec §10.1）。它仍是硬上限，收紧留到下一次只降不升的冻结 |
| construction seams | 30（0 处未标注） | 30 | jobs 的两个裸 `jobs.Service` 装配合并成 `harness.bareService()` 后回到实测值 |

`scripts/harnessmetrics/main_test.go` 锁住这条规则：① 只有被同包两个其他测试文件
引用的声明计入；② 把 `harness_test.go` 改名成 `fixtures_test.go`，数字不变；
③ 只被自己文件引用 / 从未被引用的声明不计入；④ 缺 `// seam:` 的构造点仍算重复装配。
`check_conventions.py` 的 `single-construction-site` 再补一条：同一测试文件里同类
constructor 出现多次时，每个站点都要有 `// seam:` 理由。

### M2 收尾重冻结（2026-12-01）

M2 的十八张工单把 harness 从「M1 的 fixtures」扩成「M1 + 视图/评论/历史/恢复/任务/导入导出/关联/搜索」，spec D11 为此一次性授权到 support 160,000 B、seams 51。收尾按实测值重新冻结（只降不升）：两个基线都**低于**授权值，且都覆盖实测值。

| 指标 | 实测 | 重冻结后的基线 | 说明 |
|---|---|---|---|
| support | 153,015 B | 153,600 B（向上取整到 1 KiB） | 各包分布见 `harnessmetrics -report`；`internal/app` 的 13,441 B 是端到端验收 harness（`m2_harness_test.go`） |
| construction seams | 30（0 处未标注） | 30 | 授权 51 未用满：M2 大量用例走 `testutil.NewStack`，没有新增变体实例。票 04 把 jobs 的两个回收实例换成同一个 worker 池（见豁免清单）后下调 |

重冻结的落地是 `scripts/harnessmetrics/main.go` 的两个常量；再下调时同样要在同一个 commit 里说明删掉了哪段 harness 或哪个 seam。

### 豁免清单（30 处）

`go run ./scripts/harnessmetrics -report` 逐行打印「文件:行 — 理由」；理由就写在代码里的 `// seam:` 注释中，改理由要同时改注释。当前分组：

- **变体实例（audit / configsvc / records / policy）**：`AlertQueueSize`、`ExportMaxRows`、`Retention`/`PurgeBatch`、`Publisher`、`Usage`、`CacheTTL`、Nop publisher 等构造期依赖 `app.Build` 不暴露；另外双实例用于验证热更新与跨实例缓存失效。位置见 `internal/{audit,configsvc,policy,records}/*_test.go` 的 `// seam:` 行。
- **任务基座（M2）**：`internal/platform/jobs` 需要「没有 handler 的框架实例」（未注册类型必须失败 / 不拥有 attempt 的 worker 取消是冲突）——`app.Build` 为每个类型都注册了 handler。两个用例共用 `harness.bareService()`，装配只剩一处。租约回收不再需要第二个 `Service` 实例：所有权是行上的事实（`worker_id` 与 `lease_until`），一个池里的两个 worker 就等价于两个进程，用例直接驱动真 `Lease`。
- **benchmark 注入**：`*testing.B` 没有 Stack 入口（`configsvc/benchmark_test.go`、`policy/harness_test.go` 的 benchmark）。
- **identity 豁免（spec 保留）**：固定时钟、`FastPasswordHasher`、可失败审计 sink，见 `identity/harness_test.go`。
- **collab 豁免（spec D13/R5 保留）**：固定时钟、固定 signer、告警捕获与限额覆盖；WebSocket 连接生命周期不套 `Stack`，其服务装配同样是自定义链，见 `collab/harness_test.go`。`view_collab_test.go` 的一条变体实例是视图配置协同（D2.9）：`view_op` 广播与可见性过滤需要真实的 views 服务，Stack 不暴露 collab 接缝。

### 端到端验收 harness（M2）

- `internal/app/m2_harness_test.go` 是里程碑验收的共享装配：它**不**再装配第二份服务图，而是复用 `testutil.NewStackWith`，额外做三件事——用 `Identity.Bootstrap` + `POST /v1/tenants` 从零建租户、启动 job worker 池（`NewStack` 不启动后台循环）、给出 JSON/multipart/产物下载/协同文本四个传输 helper。
- 验收时钟 `m2Clock` 是 `StackOptions.Clock` 的实例：产物保留期是时间窗口，用例要「走到七天后」而不是真的等七天。它只影响服务看到的 `Now()`；会话令牌由 JWT 库按真实时间校验，所以推进时钟不会让 token 失效，但**重新登录**仍然必要（令牌自己的 15 分钟也走同一个时钟）。
- 该文件以 `*harness*_test.go` 命名，因此它的顶层声明计入 support：这是有意的，端到端 helper 就是共享 harness 面的一部分，不该藏在度量之外。

### 改动 → 先跑的包（省一次全量）

| 改动 | 先跑 |
|---|---|
| `internal/query`（DSL/聚合/搜索编译） | `go test ./internal/query ./internal/app -run 'TestRoutes|TestRoute'` |
| `internal/records`（写入/历史/恢复） | `go test ./internal/records ./internal/collab` |
| `internal/io`（导入导出/xlsx） | `go test ./internal/io` |
| `internal/views`（类型/分组/共享/表单） | `go test ./internal/views ./internal/policy` |
| `internal/collab`（帧/CRDT/广播） | `go test ./internal/collab ./internal/crdt` |
| `internal/search`（分词/索引/reindex） | `go test ./internal/search ./internal/records` |
| `internal/policy` / `identity` | `go test ./internal/policy ./internal/identity` |
| 路由、装配、openapi | `go test ./internal/app` + `py scripts/validate_openapi.py` |
| 依赖变化 | `go mod tidy -diff` + `go run ./scripts/harnessmetrics` |

合并前收掉后台测试；把「编译期工作树被合并」当成一次脏采样，重跑而不是调基线。

### 规则

1. 新增构造点必须写 `// seam: <理由>`，否则 CI 失败；脚本只认 `// seam:` 之后的文字，理由是给人看的。
2. support 与 seams 的基线只能下调；下调时同步 `scripts/harnessmetrics/main.go` 的常量，并在同一 commit 里说明删掉了哪段 harness 或哪个 seam。
3. `Stack`/`NewStackWith` 仍是默认入口；只有上面清单里的构造期差异才允许绕过。
4. 不通过删测试或放宽断言来达标；support 降到 60 KiB 之前，60 KiB 只是目标，ratchet 基线才是硬门槛。
