# 会话留档：refactor-01…06 与 harness ratchet（2026-12-01）

本文件留档本轮长会话的交付、决策、偏差与 git 历史重写记录。原始会话与 27 个子代理会话保存在 `.scratch/archive/2026-12-01/`（不入库）：根会话 `session-47c82d5c-…` 解压为 `root-session.jsonl`，目录清单见 `sessions-manifest.md`。

## 1. 交付

- 范围：`.scratch/` 下 6 个 refactor spec、22 张工单（refactor-01…06），全部实现并合入单一集成分支 `refactor-integration`（`m1-integration` 同步到同一 tip）。
- 方式：每工单一个 worktree + 分支，按依赖顺序合入；波次内并行、波次末由 lead 合并；最后按 `code-review` 技能做 Standards/Spec 两轴评审并由单个实现代理修复。
- 结果：`go build` / `go vet` / `gofmt` 干净；24 个有测试的包全绿；`python scripts/validate_openapi.py` OK（158 operations）。

| spec | 主要内容 |
|---|---|
| 01 HTTP 帧 | `httpx.Result/Endpoint`；`errs.Error.Header`；`Decode/DecodeOptional`（UseNumber）；`PathParam`；`fail()`/`xIDOf` 清零 |
| 02 持久化 | `db.InTx/One/Collect/UniqueViolation`；Querier/uniqueConstraint/isNoRows 收敛；`errs.Internal` 336→17 |
| 03 测试装配 | `app.Build` 单一装配源；`testutil.NewStack/NewStackWith`；Seed/Ref 链；harness 副本清零 |
| 04 路由表 | 各切片 `Routes()`；`app/routes_test.go` 双向差集门禁；158 operation 带 `x-milestone` |
| 05 构造默认值 | `clock.Or`/`idgen.Or`/`ports.AuditOr`；`ports.Auditor`；直接默认构造调用归零 |
| 06 分页 | `pagination.Offset/Keyset/ForBoth` + `Page[T]`；`cursor_unsupported`；query/audit 共用 HMAC Codec |

## 2. 期间发现并修复的生产缺陷

1. 平台作用域配置写入必然回滚：`config.write/update/rollback` 未登记 `AllowSystem`，无租户审计被拒。修复 + 回归用例 `TestConfigActionsAllowPlatformScope`。
2. `records.broadcast` 告警源未登记，归因退化为 `unclassified`。修复 + 真实落库断言。

## 3. 口径与偏差

- refactor-03 的体量指标经用户修订为：support（共享 harness 支持代码，目标 60 KiB，ratchet 基线 101,356 B）、harness files / test assets（仅报告）、construction seams（28 处，全部 `// seam:` 标注；未标注即失败）。CI 已接入 `scripts/harnessmetrics`。
- refactor-06 的 `x-pagination` 枚举增加 `both`（records/records:query/视图取数/audit/alerts 实际双形态）。
- 有意行为变更：表/字段列表真正分页并返回 `total`；audit 旧无签名游标失效一次；`/v1/{tenants,users,groups}/` 尾斜杠不再接受。
- 后续建议：恢复 audit 的 schema 字段覆盖测试（原 3 个 per-package 契约测试删除后唯一没有替代物的断言）。

## 4. Git 历史线性化（2026-12-01）

目标：`git log --graph` 并行轨道 ≤3 列，保留全部原子提交与元数据，不 squash。

| 项 | 重写前 | 重写后 |
|---|---|---|
| 提交总数 | 187 | 176 |
| merge commit | 44 | 33 |
| 非 merge 提交 | 143 | 143 |
| 最大并行轨道 | 5 pipes | 1 pipe（≤2 列） |
| 最终 tree | c2047aa840106300ec10753d9cc7f47e5e1aba5e | 同左 |

- 方法：按 first-parent 顺序重放；每个 merge 的分支提交在新线上重放后重建 merge（保留原 message/author/author date/committer date）；冲突以原 merge 树为准解决。
- 143 个非 merge 提交的 message / author / author date / committer date 与原始完全一致（集合比对为空差）。
- 21 个提交的 patch hunk 因 rebase 冲突解决被重新锚定（内容由最终 tree 相等保证）。列表：test(query/records/routes/data/configsvc/policy/audit) harness 迁移、refactor(collab/audit/identity/data/views) db 骨架、feat(httpx) UseNumber、审计收敛、db Querier/uniqueConstraint/isNoRows、feat(collab) 通道、feat(link) 关联字段、fix(identity,policy) 审计回滚、feat(config) 配置。
- 被消除的 11 个提交全部是同步型 merge（`Merge branch 'm1-integration' into ...`）：

| 原 hash | 作者 | 日期 | 标题 |
|---|---|---|---|
| 7a33e708 | drysaltyfish | 2026-12-01 12:23 | merge: 对齐集成分支（records.broadcast 告警源、分页与 views/link/policy harness） |
| b463b1f9 | drysaltyfish | 2026-12-01 12:01 | merge: 对齐集成分支（平台配置无租户审计修复） |
| 9402b1d8 | drysaltyfish | 2026-12-01 11:41 | merge: 对齐集成分支（Auditor 与 handler 迁移） |
| 5f8c1196 | agent | 2026-12-01 03:53 | merge: m1-integration（工单 11 关联字段）到 m1/10-collab |
| 24b2449e | drysaltyfish | 2026-12-01 03:33 | Merge branch 'm1-integration' into m1/11-link |
| fea11117 | drysaltyfish | 2026-12-01 02:05 | Merge branch 'm1-integration' into m1/07-records |
| 7955ac03 | drysaltyfish | 2026-12-01 00:52 | merge: m1-integration |
| ff4ce13b | ONP Agent | 2026-12-01 00:23 | Merge branch 'm1-integration' into m1/fix-audit |
| 9769be31 | drysaltyfish | 2026-12-01 00:05 | Merge branch 'm1-integration' into m1/04-config |
| ac3f62ab | drysaltyfish | 2026-12-01 00:02 | Merge branch 'm1-integration' into m1/04-config |
| 44bb33cb | drysaltyfish | 2026-11-30 23:35 | Merge branch 'm1-integration' into m1/02-identity |

- 备份：tag `pre-flatten/2026-12-01` 与分支 `history/pre-flatten` 指向重写前 tip（5475e3a），可完整回溯。
- 未推送远端；`origin/main` 未改动。

## 5. 复盘（retro）候选

按严重度排序：

1. **缺少机械门禁**：本轮反复手工执行的验收 grep（`s.fail(`、`chi.URLParam`、`pageResponse`、`errs.Internal` 白名单、跨包复制）没有脚本化，只能靠会话记忆。建议新增 `scripts/check_conventions.py` 并接入 CI（与 harness ratchet 同一作业）。
2. **反馈循环偏慢**：全量 `go test ./...` 约 2–3 分钟，并行代理同时跑会造成资源争抢；约定「先包内、波次末全量」应写进 `docs/agents/test-harness.md`，并提供 `make test-pkg PKG=...`。embedded-postgres 日志被丢弃，失败时缺少上下文；建议 `TEST_LOG=1` 时透传。
3. **历史卫生**：本轮之前的网状历史需要一次性重写；约定已固化为 `docs/agents/git-history.md` 并配脚本，建议在 milestone 收尾清单里作为强制项，同时加一条 `git log --graph` 列数检查。
4. **规格验收口径**：spec 里的数字指标（≤60KB、≤2 处）没有定义测量方法，实现期需要多轮解释。新 spec 的验收条款应附测量命令或脚本（harness 指标已脚本化）。
5. **协作模板**：前期派单未带 timeline task id，多个代理反馈无法认领/回填；派单模板应固定包含 `tree=<id>; task=<id>` 与写入范围。

## 6. 本轮之后的状态

- 分支：`refactor-integration` 与 `m1-integration` 均指向线性化后的 tip；备份见 tag/branch。
- 文档：`docs/agents/{http-layer,test-harness,persistence,git-history}.md`、`docs/adr/0006`、`0007`、`docs/api/routes.md`、`docs/m1-acceptance.md` 已同步。
- 过程文档：`.scratch/refactor-01…06` 已按 issue-tracker 约定清理；本留档与原始会话在 `.scratch/archive/`。

## 7. 已采纳的复盘改进（1 / 3 / 5）

- **1 机械约定门禁**：新增 `scripts/check_conventions.py`，把本轮手工执行的验收 grep 固化为 12 项检查（`fail()`、私有解码器、legacy `pagination.Parse`、响应封装副本、重复 DB helper、`Service.Mount`/`PublicPaths`、audit 助手、直接默认构造、`chi.URLParam`、`Querier interface`、`hmac.New`、`X-Test-Tenant`、`errs.Internal(err)` 预算）。`make conventions` 与 CI 的 `Convention gate` 都跑它；负例（新增 `s.fail`）已验证会失败。
- **3 milestone 收尾清单**：`docs/agents/git-history.md` 新增强制执行清单，入口是 `make milestone-check`（spec + harness ratchet + conventions + history + vet）；`docs/agents/issue-tracker.md` 生命周期第 5 步改为先过闸门再线性化。
- **5 代理派单模板**：新增 `docs/agents/agent-delegation.md`，固定携带 `tree=<id>; task=<id>`、worktree/分支、写范围、验收命令与合并协议；`AGENTS.md` 增加指针。

未采纳（保留为待办）：2（测试反馈循环：`make test-pkg`、`TEST_LOG=1`）与 4（spec 验收条款附测量命令）。