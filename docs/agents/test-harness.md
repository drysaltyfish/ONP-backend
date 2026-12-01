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

## 3. Seed 与懒建作用域

- `Stack.Seed()` 每次返回**新** Seed 实例。懒建的默认租户只缓存于该实例，措辞是「本次 seed 会话的默认租户」。
- 隔离优先：跨 Seed 会话不共享任何数据；要共享或新建，显式调 `NewTenant()` / `NewApp()`。
- `TenantRef.App()` 的懒建缓存挂在 TenantRef 上，规则同上。
- 租户经 `Identity.CreateTenant` 创建（平台管理员作用域 + 默认密码），随后用 `ListUsers` 取回管理员用户 ID；app 经 `Data.CreateApp` 创建，因此自带默认表、字段、系统角色与 owner 绑定。

## 4. 延迟 materialize

- `AppRef.Table(extra...)` 只记录默认字段集（生产 `CreateTable` 的主字段 + 系统字段）加 extra；`TableRef.Field(spec)` 在 materialize 前可继续追加。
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
