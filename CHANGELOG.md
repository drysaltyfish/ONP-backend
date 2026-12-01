# 变更记录（CHANGELOG）

格式参考 [Keep a Changelog](https://keepachangelog.com/)，版本遵循语义化版本；API 版本见 [docs/api/openapi.yaml](docs/api/openapi.yaml) 的 `info.version`。

## [Unreleased]

### Added

- 文档金字塔：README 分层重写，新增 ARCHITECTURE/CONTRIBUTING/SECURITY/CHANGELOG、`docs/deployment.md`、`docs/api/overview.md` 与 `docs/agents/documentation.md`。
- `docs/agents/git-history.md` 与 `scripts/flatten-history.sh`：milestone 收尾线性化历史（≤3 列、不 squash、保留元数据）。
- `scripts/check_conventions.py` 与 `make conventions`：机械约定门禁；CI 增加 Convention gate。
- `docs/agents/agent-delegation.md`：代理派单模板（tree/task、写范围、验收、合并协议）。

### Changed

- `make milestone-check` 聚合 spec / harness ratchet / conventions / history / vet，作为 milestone 收尾闸门。

## [1.0.0] - 2026-12-01

M1 数据内核与实时协同，以及随后的六组行为保持型重构。

### Added

- 身份与租户：本地登录、refresh 轮换与重放吊销、账号锁定、禁用即时失效、平台管理员引导。
- 授权：系统/自定义角色、用户与组绑定、应用→表→视图继承、行谓词、字段裁剪、授权纪元缓存。
- 数据模型：应用/表/字段生命周期、14 类字段、主字段、类型转换、删除归档与恢复、限额。
- 记录：单条/批量/干跑、乐观锁、系统字段、自动编号、唯一、软删除与恢复、逐单元格操作、无空洞序号。
- 查询：嵌套筛选 DSL、类型算子、行谓词强制注入、字段裁剪、3 键排序、offset/cursor、签名游标。
- 视图：grid 视图、默认视图、筛选/排序/字段显隐与列宽、个人视图、复制、最后视图保护。
- 实时协同：WebSocket 握手、逐单元格广播、LWW/段落合并、幂等 op、断线补齐与快照、presence、背压、撤权关闭。
- 平台：配置热更新/版本回滚、功能开关、限额与用量、限流、审计查询/同步 CSV、告警聚合、健康检查。
- 关联字段：link 类型注册、目标校验、悬空摘要、批量 label 补齐、按关联筛选。
- OpenAPI 3.0 契约（158 operations）与路由差集门禁。

### Changed

- refactor-01：JSON handler 统一 `httpx.Result`/`httpx.Endpoint`、`errs.Error.Header`、统一解码与路径参数。
- refactor-02：事务与错误映射收敛到 `db.InTx/One/Collect`；`errs.Internal(err)` 从 336 处降到 17 处。
- refactor-03：测试装配收敛到 `app.Build` + `testutil.NewStack`；harness 体量与构造点 ratchet。
- refactor-04：各切片 `Routes()` 成为路由唯一事实来源；openapi 每个 operation 带 `x-milestone`。
- refactor-05：`clock.Or`/`idgen.Or`/`ports.AuditOr` 与 `ports.Auditor` 收敛构造默认值与审计写入。
- refactor-06：分页两入口（Offset/Keyset/ForBoth）、`Page[T]`、HMAC 游标；不支持的形态返回 422。

### Fixed

- 平台作用域配置写入因缺少 `AllowSystem` 审计声明而必然回滚。
- `records.broadcast` 告警源未登记导致归因退化为 `unclassified`。
- 零值 `httpx.Result.Status` 与 nil body 的响应头行为。

### Security

- audit 旧的无签名游标失效一次（改为 HMAC 签名）；旧游标请求返回 422，属预期破坏性变更。

## [0.1.0] - 2026-11-30

### Added

- 仓库初始化：Go 模块、CI、Dockerfile 与 docker-compose、OpenAPI 校验脚本。
