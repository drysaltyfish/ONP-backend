# 测试装配约定（Stack）

本文件记录 refactor-03 定下的测试装配契约。实现完成后，`internal/testutil` 的 Stack 必须与本文一致；改动契约先改本文。

## 1. 装配来源

- 服务装配只有一个来源：`app.Build(ctx, app.Deps) (*app.Runtime, error)`。测试调同一个函数，禁止在测试里重写构造链。
- `Build` 只装配服务，不组装路由。测试用 `server.New` 组路由，中间件链与生产一致（含限流）。
- 认证差异落在 `server.New` 的 Authenticator 参数上，不落在路由或中间件上。

## 2. Stack

- `testutil.Stack(t)` 提供 `Pool`、`Runtime`、`Server`、`Client()`；所有清理走 `t.Cleanup`。
- 测试认证默认用 `X-Test-Tenant` 适配器；需要真实令牌的用例用 `Stack.LoginAs(userID)`。

## 3. Seed 与懒建作用域

- `Stack.Seed()` 每次返回**新** Seed 实例。懒建的默认租户只缓存于该实例，文档措辞是「本次 seed 会话的默认租户」。
- 隔离优先：跨 Seed 会话不共享任何数据；要共享或新建，显式调 `NewTenant()` / `NewApp()`。
- `TenantRef.App()` 的懒建缓存挂在 TenantRef 上，规则同上。

## 4. 延迟 materialize

- `Table(extra...)` 只记录默认字段 + extra；`Field(spec)` 在 materialize 前可继续追加。
- 首次消费（取 TableID、`View()`、`Record()`）时建表；materialize 之后再调 `Field()` 是编程错误，直接 `t.Fatalf`。
- `extra` 只追加不覆盖；要改默认字段必须 `NewTable(fields...)`。

## 5. 错误与默认值

- 每个 builder 方法 `t.Helper()` 开头，失败即 `t.Fatalf`，不累积 error，不静默吞错。
- `Record(values)` 立即走 `records.CreateRecord`，类型/必填/唯一/序号错误当场暴露。
- 默认值全部来自生产代码路径：`Table` 走 CreateTable（主字段 + 系统字段），`View` 走 view hook（表格 / grid / public / 全字段可见 / 无宽度 / RowHeight=short / 无 filter 无 sort），`Record` 走 CreateRecord。

## 6. 叶子节点

`FieldRef` 与 `RecordRef` 是终点，不再挂子方法。父指针不导出，外部不能手工拼 Ref。