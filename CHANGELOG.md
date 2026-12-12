# 变更记录（CHANGELOG）

格式参考 [Keep a Changelog](https://keepachangelog.com/)，版本遵循语义化版本；API 版本见 [docs/api/openapi.yaml](docs/api/openapi.yaml) 的 `info.version`。

## [Unreleased] — M2 呈现与协作

M2 把 M1 的「单表内核」扩成「可呈现、可协作、可进出」的产品闭环：五种视图、评论与历史、导入导出、双向关联与查找引用、字符级协同与全表搜索。规格与验收证据见 [docs/m2-acceptance.md](docs/m2-acceptance.md)。

### Added

- 视图：表格/看板/日历/甘特/表单五种类型与逐类型配置校验；一或两个维度分组并在取数时返回 `groups` 摘要；分组 + cursor 返回 422。
- 视图共享：`restricted` 可见性与主体白名单（`view_subjects`）、共享令牌（`view_share_tokens`，只存哈希、撤销即时失效、仍需登录）、视图级绑定 `BindView`；表单视图配置读写（公开提交仍属 M3）；视图配置协同（独立版本空间 + `view_op`/`view_deleted` 帧，补齐语义为快照一致）。
- 评论：记录与单元格评论、一层回复、解决标记、软删除、单记录 1,000 上限；`comment:create`/`comment:manage` 动作族；结构化 @提及与通知收件箱（`GET /v1/notifications`、`POST /v1/notifications:read`），无读权限的被提及者不产生通知。
- 历史：记录级与表级字段变更历史（谁、何时、旧值→新值、`request_id` 归组），字段可读性裁剪 + `fields_omitted`；`history.retention_days`（默认 180）与 `collab.resume_max_ops` 拆成两个窗口；记录级同步恢复与表级异步恢复（10,000 条上限、`suppressed` + 摘要帧、超窗口 422 `validation.history_unavailable`）。
- 数据进出：CSV/JSON/xlsx 导入（干跑逐行错误报告、表头映射、整次单事务、失败/取消整体回滚）与按视图或筛选导出（CSV/JSON/xlsx，xlsx 保留数字与日期原生类型与列宽）；异步任务基座（`jobs`/`job_artifacts`、状态机、租约回收、取消/重试、产物 7 天过期 → 410、流式下载）；异步审计导出。
- 关系与检索：`duplex_link` 双向关联（自动镜像字段、联动删除）、`record_links` 边表为唯一事实源（可重入回填 + 每日自动修复）、`lookup` 查找引用（单跳、只读、可筛选、不可排序/聚合）；`POST /v1/tables/{id}/records:aggregate`（count/sum/avg/min/max、≤2 维分组、桶上限 1,000）与 `GET /v1/tables/{id}/records:search`（中文分词、高亮、`search_model` 自检 + reindex）。
- 协同：字符级 CRDT（`reearth/ygo`，Yjs V1/V2 线格式兼容）、单元格式文档粒度、状态向量补齐、快照压缩（200 条或 512 KiB）、四类降级告警。
- 平台：`jobs.workers`/`jobs.tenant_concurrency`/`limit.import_file_bytes`/`limit.import_rows`/`history.retention_days`/`search.model` 配置键；`POST /v1/admin/search:reindex`（platform_admin）。
- 文档：新增 [docs/m2-acceptance.md](docs/m2-acceptance.md)、`docs/comments.md`、`docs/crdt.md`、`docs/imports-exports.md`、`docs/jobs.md`、`docs/lookup.md`、`docs/search.md` 与 ADR 0008–0013；README/ARCHITECTURE/SECURITY/GLOSSARY/部署文档同步到 M2。
- 文档金字塔：README 分层重写，新增 ARCHITECTURE/CONTRIBUTING/SECURITY/CHANGELOG、`docs/deployment.md`、`docs/api/overview.md` 与 `docs/agents/documentation.md`。
- `docs/agents/git-history.md` 与 `scripts/flatten-history.sh`：milestone 收尾线性化历史（≤3 列、不 squash、保留元数据）。
- `scripts/check_conventions.py` 与 `make conventions`：机械约定门禁；CI 增加 Convention gate。
- `docs/agents/agent-delegation.md`：代理派单模板（tree/task、写范围、验收、合并协议）。
- 不可达代码治理：`make deadcode`（x/tools deadcode v0.49.0，`-json -test`）接入 `milestone-check`、`make ci` 与 CI 的 test job；结果按 [docs/agents/dead-code.md](docs/agents/dead-code.md) 分类，误报/保留接缝只进 `scripts/deadcode-allow.txt`（只减不增）；`go vet`、staticcheck SA4020 与全程序可达性的分工写入同一文档。
- 冒烟脚本决策（[docs/testing.md](docs/testing.md)）：M1/M2 验收的 curl + jq 序列暂不迁移 Hurl/runn，并列出三个迁移触发信号。
- 记录可写性下发：读响应（列表、`:query`、单条、视图取数、协同快照与搜索）与写入响应在 `Record` 上带
  `can_write`（行级，按当前值判定）与 `fields_writable`（字段级，升序，已排除服务端维护字段），前端因此能在
  编辑前区分可写/行只读/字段只读/无权限；见 [ADR-0017](docs/adr/0017-record-writability.md) 与
  [docs/records.md](docs/records.md)。

### Changed

- 文本合并从段落级三段合并升级为字符级 CRDT；`merge3` 只保留为降级与旧客户端兼容路径。
- 视图判定的资源 ID 从 `table.ID` 改为 `view_id`；新增 `view` 绑定层级，判定顺序为表级 → 视图级（视图级只能收窄或授予 `view:read`/`view:manage`）。
- 关联写路径改为「边表 → 派生」：`records.data` 的关联值不再是第二事实源。
- 导入语义从「分批提交且可回滚整次」改为「整次单事务，失败/取消整体回滚」。
- 产物下载统一为 `GET /v1/artifacts/{id}/content`（不再有按业务资源的下载 URL）；审计导出新增异步形态。
- `make milestone-check` 聚合 spec / harness ratchet / conventions / history / fmt / mod / vet / test，作为 milestone 收尾闸门。
- 门禁（refactor-07 票 29）：CI 的 `push` 覆盖所有分支并新增独立的 `history` job 与一条 `make milestone-check` job；golangci-lint 钉在 v1.64.8（v2 迁移另开票）并补 `errcheck` / `errorlint` / `staticcheck`；`scripts/check_conventions.py` 新增三条结构检查（裸 `http.HandlerFunc`、`pagination.Page` 字面量、`tx.Rollback` 归属）与「同文件同类构造点」守门，扫描根扩到 `cmd/` 与 `scripts/`，`docs-links` 覆盖全部 57 个 md；`harnessmetrics` 的 support 改为「被同包 ≥2 个其他测试文件引用的顶层非 Test 声明」，与文件名解耦。
- harness ratchet 在 M2 收尾按实测重新冻结：support 153,600 B（实测 153,015 B）、construction seams 32（实测 32）。
- 规格裁决：F-COL-002 原先「`base_version` 落后 → 返回 `conflict` 并附当前值、不覆盖」的验收被 F-COL-006 取代（最后写入者胜），`conflict` 帧只保留 `record_deleted` 与 `base_version_ahead`；客户端改用 `op_applied.previous_value` 与审计前值提示覆盖（见 FEATURES §11 F-COL-002 的裁决句）。
- 规格口径统一（refactor-07 票 28）：FEATURES §5.5 与 §11 F-COL-006 现在是**同一句**——REST 更新是乐观锁（版本不匹配返回 409 `record.version_conflict`），协同 `base_version` 落后是后写胜（不返回 `conflict`，`op_applied.overwritten=true` 并带前值）；此后改这条语义要同时改两处。

### Removed

- 删除全程序分析确认不可达的 4 个 helper（`fieldtype.OptionNames`、`link.FieldValidator.Hooks`、`httpx.AuditRequestID`、`records.OperatorRule.TakesRange`）与 `reqctx` 的 AuthEpoch 上下文写读接缝（令牌纪元校验仍在 `identity.Authenticator`）。
- 删除 `configsvc.RequireFeature` 中间件（零生产调用方，D15）：F-PLT-003 的「关闭时相关端点 501」语义改为随 M3+ 首个需要门控的端点一起交付；开关的读写、生效值与变更审计全部保留（见 FEATURES §20 F-PLT-003）。

### Fixed

- 视图分组配置引用已删字段/主体时按降级 + warning 处理，不再让整张视图不可读。
- 门禁回归（refactor-07 票 29）：集成分支上 `harnessmetrics` 红的两项收回到基线内——support 156,048 B → 113,208 B（改口径并并入集成分支后实测）、construction sites 31 → 30（`jobs_test` 与 `cancel_ownership_test` 的两个裸 `jobs.Service` 装配合并成 `harness.bareService()`），`duplicates` 2 → 0；票 00 残余的「一次性累计窗口 / 固定预算」统一为 base × GOMAXPROCS 并在每次读前重新 arm（`internal/search/collab_test.go`、`internal/app/wiring_test.go`、`internal/platform/jobs` 租约用例、`internal/policy` 缓存 TTL、`internal/io` 的 50k 导入导出）。
- 搜索在分词模型不一致时返回 409 而不是给出与索引不同空间的结果。
- 文档校准：协同断线补齐上限统一为 10,000（= `collab.DefaultResumeMaxOps`）、harness support 实测统一为 153,015 B、FEATURES §5.3 的限额分类补上 413/422 的 7 个码、openapi 视图创建描述去掉 M1 口径并把从未返回过的 `validation.view_config_unsupported` 换成 422 `validation.invalid` + `details.fields[]`、README 的契约门禁措辞收窄为「挂载与认证不漂移」。
- 文档校准（refactor-07 票 28）：§21 里程碑矩阵按 `x-milestone` 回填（`GET /admin/usage` 归 M2；通知最小收件箱归 M2，订阅/Webhook/汇总留 M4）、F-CLB-006 的 API 行拆出 M2 部分并指回 F-CLB-003、§5.3 补齐 15 个已实现但全库无登记的错误码与 `limit.mention_count_exceeded`、§6.1 补 `limit.view_count`（默认 50）并把表级恢复与每记录评论数两行标成编译期常量、ARCHITECTURE §5 合并 `internal/link` 重复行、docs/testing.md 的契约门禁改为「已强制」、docs/api/overview.md 把 `GET /jobs/{job_id}` 归回 `none`、GLOSSARY 补评论/通知/表单/提及/共享令牌/presence/抑制广播七个 M2 名词、openapi 的 `mentions` 补 `maxItems: 50` 与 comments/notifications:read 的两处 422 限额码、`/admin/search:reindex` 的 `requestBody.required` 改为 `true`。

### Security

- 共享令牌只解锁视图，不放宽记录与字段权限；令牌只存哈希，明文仅在创建响应出现一次。
- multipart 上传端点在白名单内单独限流与体积上限，文件名不参与磁盘路径；产物路径只由服务端签发的 ID 组成。
- 历史、导出、干跑报告与通知正文一律按字段可读性裁剪。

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

### M2 收口（2026-12-03，M2-20a–20k）

- 门禁：新增 `scripts/gate.sh` + `make gate`（合并前按上次全绿点跑改动包）与 `scripts/check_ratchets.py`（棘轮只降不升，CI 拦抬高）；`scripts/check_conventions.py` 拆成 25 个检查模块（入口与输出不变）；CI 不再为备份 ref 跑全量。
- 恢复：表级恢复的完整判据下沉到单元格——唯一保留写入在目标点之后的单元格不再被静默清空，不可回答的非空单元格逐条跳过并带 `field_id`（`history.incomplete`）；行谓词改由 query 编译成 SQL（`records.RowScopeCompiler`），表级恢复的行集只有一处产地；[ADR-0015](docs/adr/0015-table-restore-batching.md) 裁决 M2 不分批、[ADR-0016](docs/adr/0016-history-predicate-inversion.md) 记录判据与倒置。
- 游标：审计与告警列表的游标绑定资源与筛选，跨列表/改筛选一律 422；改动前签发的游标一次性失效（预期破坏性变更，客户端从第一页重来）。
- 视图取数：`query.Page` 拆成 `PrepareScope` + `PageInScope`，视图读一次解析读上下文。
- 任务：`jobs.setProgress` 不再覆盖 `phase=cancelling`，长时间上报进度的任务在取消后不再显示回退的相位。
- lint：golangci-lint 迁到 v2.5.0，`staticcheck` 钉 `SA*` 保持 v1 等价，本地与 CI 共用 `make lint`。
- 棘轮冻结（合并态实测）：support 116,749 B、构造点 29、`errs.Internal` 26、自造 cause 8、值无关 `db.One` 87。
### Security

- audit 旧的无签名游标失效一次（改为 HMAC 签名）；旧游标请求返回 422，属预期破坏性变更。

## [0.1.0] - 2026-11-30

### Added

- 仓库初始化：Go 模块、CI、Dockerfile 与 docker-compose、OpenAPI 校验脚本。
