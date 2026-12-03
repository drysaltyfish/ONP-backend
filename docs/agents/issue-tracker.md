# Issue tracker：本地 Markdown

本仓库的 issues、tickets 与 spec 全部以 Markdown 文件存放在 `.scratch/` 下，**只留本地、不推送云端**。`.scratch/` 已写入 `.gitignore`，GitHub Issues 不参与本仓库的工作流。

## 约定

- 一个 feature 一个目录：`.scratch/<feature-slug>/`
- spec 是 `.scratch/<feature-slug>/spec.md`
- 实现工单是一票一文件：`.scratch/<feature-slug>/issues/<NN>-<slug>.md`，从 `01` 开始编号，**不要**写成单个合并的 tickets 文件
- 工单文件顶部附近用 `Status:` 行记录三态，角色字符串见 `triage-labels.md`
- 评论与讨论追加到文件末尾的 `## Comments` 标题下
- 不要在 GitHub 上开 Issue 或 PR 来承载这些内容；也不要执行 `gh issue create`

## 票面模板（最小字段集）

每张票一个文件，字段固定。缺字段的票不接受派单：代理要靠「任务坐标」认领、靠「写范围」避免写冲突、靠「红证据」证明用例真的先红过。

```text
# <feature>-<NN> <一句话标题>

Status: <角色字符串，见 triage-labels.md>
Merged: —（合入后填 commit）
类型: <feat|fix|chore|docs|refactor|test>(<scope>)｜波次: <里程碑内第几波>｜依赖: <票号，或「无」>
任务坐标: tree=<tree-id>; task=<task-id>
规格: <spec 路径 + 章节；无对应规格时写「无」>
工作区: 主仓库 <path>（只读）；worktree <path>；分支 <branch>；基线 <sha>

## 目标
## 现状（实测数字 / 复现步骤）
## 实现范围
## 写范围 / 禁改
## 红证据
## 验收（命令 + 期望输出）
## 提交协议（中文 conventional，一个逻辑单元一个 commit；不 push、不合回集成分支）
```

口径：

- **「红证据」不得为空**（P0 / P1 票）：贴先红后绿的失败输出片段，或指向能复现该红的提交。评审按这一格判定，票面写「跑通了」不算证据（retro 2026-12-02-refactor-07 §6.3）。P2 / P3 票允许写「无（不改行为）」，但必须显式写，不能留空。
- **「现状」必须是可复算的证据**：写 `file:line`、命令与其输出，或一条会失败的用例；不要写叙述。M2 收口时三条现状叙述被证伪：「视图取数把 scope 解析两遍」（实测 `records.ReadScope` 在视图读路径只调用一次）、「spec 候选 A3」（spec 里没有此条目）、「让 `progress` 返回非取消错误注入失败」（该错误在 job 路径不可达）。派单前先自己跑一遍这一格，跑不出票面写的结果就先改票面。
- **`.scratch/` 不入 CI**，所以这一格只落模板与口径，不做机械检查；漏填由派单与评审核对。这条偏差在 M2-20a 的回复里登记过：机械检查需要票面进仓库，而那与本文件开头的「只留本地」冲突。

## 技能说「publish to the issue tracker」时

在 `.scratch/<feature-slug>/` 下新建文件（目录不存在就创建）。

## 技能说「fetch the relevant ticket」时

直接读取被引用的路径。用户通常会直接给出路径或工单编号。

## 生命周期：实现结束后清空过程文档

本仓库的硬性约定，执行类技能必须遵守：

1. **实现结束后**，把该 feature 目录下的**所有过程文档清空删除**：整个 `.scratch/<feature-slug>/`，包括 `spec.md` 与 `issues/`。
2. **只保留最终约定的文档**，即被实现结果确认下来的稳定产物：
   - 领域术语 → `GLOSSARY.md`（由 `/domain-modeling` 维护）
   - 架构决策 → `docs/adr/NNNN-<slug>.md`
   - 长期有效的工程约定 → `AGENTS.md` 或 `docs/agents/*.md`
3. 删除之前，先把「最终约定」沉淀到上述位置；不要为了保留历史而留下 `.scratch/` 里的草稿。
4. `.scratch/` 不入库，所以清理不会产生 git 历史噪音，也不需要额外的「归档」目录。
5. **里程碑文档同步**：按 `docs/agents/documentation.md` 更新 README / ARCHITECTURE / CHANGELOG / 验收记录等；没有变化的项在留档里注明“无变化”。
6. **里程碑最后一步**：先跑 `make milestone-check`（spec / harness ratchet / conventions / history / vet），再按 `docs/agents/git-history.md` 的清单线性化历史，并保留 `pre-flatten/<date>` 备份与 `docs/retro/` 留档。

## Wayfinding 操作

供 `/wayfinder` 使用。**map** 是一张图，每个 ticket 一个 **child** 文件。

- **Map**：`.scratch/<effort>/map.md`（Notes / Decisions-so-far / Fog 正文）。
- **Child ticket**：`.scratch/<effort>/issues/NN-<slug>.md`，从 `01` 开始编号，问题写在正文里。`Type:` 行记录 ticket 类型（`research`/`prototype`/`grilling`/`task`），`Status:` 行记录 `claimed`/`resolved`。
- **Blocking**：顶部附近的 `Blocked by: NN, NN` 行。当它列出的每个文件都是 `resolved` 时，该 ticket 才算 unblocked。
- **Frontier**：扫描 `.scratch/<effort>/issues/`，找出未关闭、unblocked、未认领的文件；编号最小者优先。
- **Claim**：先设 `Status: claimed` 并保存，再开始任何工作。
- **Resolve**：在 `## Answer` 标题下追加答案，设 `Status: resolved`，然后把上下文指针（要点 + 链接）追加到 `map.md` 的 Decisions-so-far。
