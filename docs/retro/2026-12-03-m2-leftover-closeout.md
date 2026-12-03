# M2 遗留收口留档（2026-12-03）

本文件收口 2026-12-02 retro 移交的开放项：它们被判定为 M2 的债而非 M3 的新功能，按 M2-20a–20k 拆票执行，并在收口时把可机械化的教训落成门禁与文档。

## 0. 摘要

- 范围：`docs/retro/2026-12-02-refactor-07.md` §8（10 项）与 §11（9 条环境改进）；核对基线 `main` = `544cb6d`。
- 结果：§8 的 10 项中 3 项已在 refactor-08 核销、1 项转为已知限制、6 项拆票；本轮 20a–20k 共 11 张，9 张落地、1 张裁决不做（20i）、1 张收尾（20k）。
- 产品语义有两处裁决：表级恢复**不分批**（ADR-0015）、历史完整判据**下沉到单元格**且行谓词改由 query 编译（ADR-0016）。后者顺带修掉一个会静默清空单元格的判据缺陷。
- 门禁从「收尾才发现红」变成「合入前必跑」：`scripts/gate.sh` + `make gate`、`scripts/check_ratchets.py`（抬高棘轮即红）、CI 排除备份 ref、票面模板补「红证据」与「现状证据」口径。

## 1. 票表

| 票 | 内容 | 合入 |
|---|---|---|
| 20a | 门禁冻结：support/构造点/errs 预算压到实测，`check_ratchets.py`、`gate.sh`、CI 过滤与 fetch-depth、票模板、AGENTS 无 make 说明 | `a727541` |
| 20b | 审计/告警游标绑定资源与筛选指纹，跨列表/改筛选 422 | `41a3ebf` |
| 20c | `Page` 拆成 `PrepareScope` + `PageInScope`，视图取数一次解析 | `211ba3a` |
| 20d | ADR-0015：表级恢复 M2 不分批，冻结取消/进度/失败语义 | `46f6a7c` |
| 20e | ADR-0016：判据下沉到单元格，行谓词由 query 编译并对 records 后置绑定 | `e2176d1` |
| 20f | golangci-lint v2.5.0 迁移，`staticcheck` 钉 `SA*` 保持 v1 等价 | `93e2d99` |
| 20g | conventions 拆 25 个检查模块（入口保留）、`clean-worktrees.sh`、合并协议补 `gh run` 回写 | `b8e8e00` |
| 20h | `setProgress` 保留 `cancelling`；取消/行锁串行化/失败无痕三组证据 | `9b84f44` |
| 20j | 判据下沉实现 + `RowScopeCompiler` 端口；删 `historySpan`/`recordHistories`/`completeSince`/`covers` | `5a749dc` |
| 20k | 恢复取消用例的 409 分支修复（`harness.str` 只读顶层键导致该分支是死的） | `4e99846` |

## 2. 三个裁决

### 2.1 ADR-0015：M2 不分批

`FEATURES.md` F-CLB-005 的两条验收先定：「worker 在**单事务**内重放」与「取消 → 事务整体回滚、库里看不到任何写入」。分批 + 已提交保留会同时违反它们，且部分提交会把表停在 P 与当前状态之间**从未存在过**的历史点。收益（更小锁窗口、取消后部分存活）只在抬高 10,000 上限之后成立，所以分批作为备选 A 的完整设计写进 ADR，挂在「规格抬高上限」这个触发条件之后。

### 2.2 ADR-0016：判据下沉 + 谓词编译

旧判据（`completeSince` + `cellsCovered`）是回放读之外的第二份读，两个方向都会错：过保守（整条跳过）与不够保守（`covers` 只看「有保留写入」，不看写入是否在目标点之前——唯一保留写入在 T 之后时会把「T 之前没有写入」读成空并清掉）。新判据：单元格在 T 可回答 ⇔ 回放读有 ≤ T 的保留写入，或记录 `created_at ≥ cutoff`（依赖「T 在窗口内」，`restorePointOf` 已保证）。行谓词改由 query 编译成 SQL、对 `records` 后置绑定并由 `Ready()` 拒绝未绑定的图，使表级恢复的行集只有一处产地。

### 2.3 20i：不做

视图取数还有两处二次解析：views 的 `load`/`checkView` 与 `PrepareScope` 各读一次表/字段；分组取数的 `Aggregate` 内部再解一次 scope。整条请求「只解析一次」会牵动 `EffectiveRead` 需要「全部活动字段」而 scope 只带「可读字段」的语义，收益是性能而非正确性，记录在 20c 的 Comments，不阻塞 M2 收口。

## 3. 合并期的两次顺序坑（复盘项 2 的证据）

- **support 基线**：20a 在分支上测得 116,507 B，但先合入的 20c/20h 增加了测试支撑面，合并态是 116,749 B。照原值合入 `harnessmetrics` 直接红；事后抬值又会被 `check_ratchets.py` 判抬高。解法是合并提交里取合并态实测值并在注释写清来源。
- **errs 预算**：20a 把 `errs.Internal` 冻到 26，而 20c 新增了一个 `errs.Internal(errors.New(...))` 站点（27）。解法不是抬预算，而是让站点说清来源：零 scope 是调用方违反端口契约，改用 `errs.Port`，计数回到 26。

## 4. 复盘项（按严重度）

1. **并行全量套件会让门禁假红**（自动化检查／工具经济）。同机两个代理同时跑全量时，`internal/collab` 在某次 gate 里 i/o timeout 335s 失败，空载 141s 绿。已落地：`scripts/gate.sh` 用 `mkdir` 原子锁保证同一台机器同时只有一次 gate，锁被占时 exit 2 并打印持有者 pid；无主/死进程的锁自动清理。收口当天再复现一次（镜像 clone 演练与全量套件同时跑）：`TestResumeWindowCountBoundary` 162s 失败，演练结束、机器空载后复跑 32 包全绿——同一个形态，说明锁只守得住 `gate.sh`，守不住「顺手再起一份测试」。
2. **棘轮基线只在合并态测量**（自动化检查）。已落地在 `docs/agents/agent-delegation.md` 的「环境事实」：分支上的实测值会被先合入的票改掉，合并方负责在合并态重测并在合并提交说明里写清来源。
3. **票面「现状」必须可复算**（编码标准→机械检查）。本轮有三条现状叙述被证伪（20c 的「解析两遍」、20e 的「spec 候选 A3」、20h 的失败注入不可达）。已落地在 `docs/agents/issue-tracker.md`：写 `file:line`／命令输出／会失败的用例，派单前自己跑一遍。
4. **派单必须给 `.scratch` 绝对路径**（信息可达性）。worktree 是干净检出，`.scratch/` 被 gitignore，代理在 worktree 里读不到票面。已落地在派单模板的「环境事实」。
5. **共享机器上不要覆盖全局工具**（工具经济）。20f 把全局 `golangci-lint` v1.64.8 换成 v2.5.0，其他并行代理的下一次 lint 就换了版本。已落地在派单模板：用独立 `GOBIN` 或 `go run` 钉版本。
6. **跨分支的 ADR 链接会让 `docs-links` 红**（自动化检查）。20e 的分支引用尚不存在的 0015 时只能写 inline code，合入后必须改回链接（本轮由 lead 在合并后补）。机械化的方向是让 `docs-links` 对「目标在 main 存在、分支尚未合并」给 warning 而不是 FAIL；本次先按约定处理。
7. **遗留清单写命令，不写数字**（导航）。12-02 retro §8 里的「14 处 not-configured 守卫」「27 处」等在 refactor-08 之后全部过期，核对多花了几轮。后续遗留清单应写「`grep errNotConfigured` 的结果」而不是当时的计数。
8. **`edit` 工具在 Windows 偶发 `ReplaceFileW EIO`**（工具经济）。本轮遇到一次，重试即成功；属环境层问题（工具应自带一次重试），仓库文档只记一句「重试一次，不要改写文件」。
9. **gate 的 `last-green` 是本机状态**（信息可达性）。worktree 里没有 `.gate/`，代理跑 gate 会退化为全量。已落地在派单模板：合并前的 gate 在主仓库跑。

## 5. 收口后的状态与遗留

`main` = `4e99846`（20k 合并；本留档在其后一次 docs 提交）。验收表的「遗留与后续」已从待办表改成收口记录，20a–20k 全部落地（20i 除外，见 §2.3）。

收口时的门禁状态（全部实跑）：

- `bash scripts/gate.sh` → GREEN at `4e99846`（changed: `./internal/records` 137s；vet/build 全模块）。
- `py scripts/check_conventions.py` → `OK`（docs-links 61 个 md、file-length 最长 995）。
- `py scripts/check_ratchets.py` → `OK`（五项只降不升）。
- `GOTOOLCHAIN=go1.25.5 golangci-lint run --timeout=10m` → `0 issues.`
- `go test ./... -count=1 -timeout 40m`（20j 合并态 `5a749dc`）→ 32 个包 ok、0 FAIL。

收口后仍成立、但不属本轮范围的项：

- **20i**：见 §2.3，不做。
- **不缓冲 body 的幂等指纹**：按声明长度参与指纹，chunked 上传不区分内容，已在 `docs/api/overview.md` 写明；内容敏感指纹属新需求。
- **单实例边界**：协同广播、限流、判定缓存、任务 worker 与产物存储在进程内，多实例需替换发布层与对象存储。
- **`golangci-lint` 扩到 S/ST/QF**：6 个既有站点列在 `.golangci.yml` 注释里，另开票。

## 6. 边界

- 未 push；远端 CI 结论需在推送后用 `gh run list` 收回（合并协议已写）。
- 历史已线性化（见 §7）：648 个提交 / 102 个 merge → 2 列，tree 不变；备份 ref 保留，未 push。
- `.scratch/m2-presentation/` 的票面已按 `docs/agents/issue-tracker.md` 的生命周期清空；稳定结论沉淀在 `docs/adr/0015`、`docs/adr/0016`、`docs/m2-acceptance.md` 与本文件。
## 7. 历史线性化（2026-12-03）

按 [git-history.md](../agents/git-history.md) 的清单执行：先镜像 clone 演练，再在主仓实跑。

| 项 | 重写前 | 重写后 |
|---|---|---|
| 提交总数 | 648 | 648 |
| merge commit | 102 | 102（全部按原 merge 树重建，消除 0） |
| 非 merge 提交 | 546 | 546（不 squash、不丢） |
| 最大并行轨道 | 4 列 | **2 列** |
| 最终 tree | `9432b950d4a6bdf822b9109492876b64d16eb162` | 同左 |

- 备份：`pre-flatten/2026-12-03`（tag，指向 `3daaf3f`）与 `history/pre-flatten-2026-12-03`（branch）。
- 脚本输出：`merges_rebuilt=102 merges_eliminated=0 picks=545 conflicts=1`、`tree_match=YES`、`graph_columns=2`。演练与主仓实跑逐项一致。
- 校验：`git rev-parse HEAD^{tree} pre-flatten/2026-12-03^{tree}` 一致；`--no-merges` 的 `an|ad|s` 多重集 diff 为空；含 committer 全字段（`an|ae|aD|cn|ce|cD|s`）的多重集 diff 也为空；`flatten-history.sh --check` = 2 列。
- 本次没有「被消除的 merge」可列：10 张票的合入都带第二父侧提交，102 个 merge 全部按原 merge 树重建；`conflicts=1` 的那一个提交的 patch hunk 有重锚定（tree 一致保证内容等价）。
- 分支归位：`main` = `m2-integration` = `4599696`；`origin/main` 仍是旧历史。**未 push**，force-push 属团队决定。本留档的补记提交都在新历史之上，`--check` 仍为 2 列。
- 线性化后复跑：`go test ./... -count=1` → 32 个包 ok、0 FAIL；`harnessmetrics`/`check_conventions`/`check_ratchets`/`validate_openapi`/`gofmt`/`go mod tidy -diff`/`go vet` 全部 OK；`bash scripts/gate.sh` 在 `b2a2060` 绿。

