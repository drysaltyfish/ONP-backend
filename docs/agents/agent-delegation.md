# 代理派单模板（Team Lead → 实现代理）

本文件固定本仓库派单时必须携带的上下文。派单缺项会直接导致代理无法认领任务、重复探索或写冲突；`docs/agents/issue-tracker.md` 与 `docs/agents/git-history.md` 的流程都建立在“任务可追踪、范围可核对”之上。

## 必填字段

1. **任务坐标**：`tree=<tree-id>; task=<task-id>`（Timeline 节点），便于代理 claim 与回填结果；没有对应节点就先建节点再派单。
2. **工作区**：主仓库绝对路径（只读）、worktree 绝对路径、分支名、基线 commit。代理不得直接改主仓库或集成分支。
3. **范围**：要改的文件/包（写范围）；明确禁改项（如 `.scratch/`、`docs/api/openapi.yaml`、其他人的测试文件）。
4. **规格指针**：spec 与工单路径（绝对路径），以及必须遵守的工程约定（指向 `docs/agents/*.md`，不要复制正文）。
5. **验收**：可执行的命令（`go build ./...`、包内 `go test`、特定 grep、脚本），以及“测试不放宽断言”的硬标准。
6. **合并协议**：在分支上小步提交（中文 conventional）、不合并回集成分支、不 push；**合并前跑 `make gate`**（本机无 make 时 `bash scripts/gate.sh`）：无 `.gate/last-green` 时跑全量，有则只跑自上次全绿以来改过的包，并要求 `go vet ./...`、`go build ./...` 同绿；有 Go 改动时再加 `make deadcode`（全程序可达性，分类见 `docs/agents/dead-code.md`）；红着不许合。**推完 CI 要把结论收回**：`gh run list -L 1`（长任务用 `gh run watch`）确认该 commit 的 run 结论，并把 run id 与结论写进合并提交说明——本地 gate 绿不等于远端绿（retro 2026-12-02-refactor-07 §11.7：全程只看本地，收尾才发现远端结论）。冲突由谁解决（默认 lead）。
7. **回复格式**：commit 列表、改动文件数、实际运行的命令与结果、偏差、冲突提示。

## 环境事实（M2 收口复盘补，2026-12-03）

派单时把这些一起交代，能省掉一轮探索或一次假红：

- **票面只在主仓库**：`.scratch/` 被 gitignore，worktree 是干净检出，里面没有票面。派单必须给**绝对路径**（`<主仓库>/.scratch/<feature>/issues/NN-*.md`，只读），并写明「不要假设 worktree 里有 `.scratch/`」。
- **gate 的状态是每个 checkout 各自的**：`.gate/last-green` 本机、gitignored，新 worktree 里没有，跑 `bash scripts/gate.sh` 会退化为全量。合并前的 gate 一律在主仓库跑；`.gate/lock` 保证同一台机器同时只有一次 gate（并发全量套件会抢 embedded-postgres，产生无关包的假红）。
- **不要在共享机器上覆盖全局工具**：`golangci-lint`、Go 工具链这类全局安装会被并行代理共用（M2 收口时把全局 v1 换成 v2，其他代理的下一次 lint 就换了版本）。需要别的版本用独立 `GOBIN` 或 `go run` 钉版本。
- **棘轮基线只在合并态测量**：分支上测到的数字会被先合入的票改掉（M2 收口：20a 分支 116,507 → 合并态 116,749；20c 新增的 `errs.Internal` 27 会把 20a 的 26 顶红）。合并方负责在合并态重测，并在合并提交说明里写清数字来源。
## 模板

```text
你实现 ONP-backend 的工单 <feature>/<ticket>（<一句话标题>）。

任务坐标：tree=<tree-id>; task=<task-id>
工作区：主仓库 <path>（只读）；worktree <path>；分支 <branch>；基线 <sha>
先读：<spec 路径>、<ticket 路径>、<相关 docs/agents 文档>、<已有样板文件>
写范围：<允许改的文件/包>；禁改：.scratch/、openapi.yaml、<其他>

实现范围：
- ...

验收（必须全部实跑并贴结果）：
- gofmt -l . / go vet ./... / go build ./...
- go test ./internal/<pkg> -count=1
- <repo 约定 grep 或脚本>
- 不放宽、不删除任何现有断言

提交：中文 conventional，一个逻辑单元一个 commit；不合并回集成分支、不 push。
回复：commit 列表 / 改动文件数 / 命令与结果 / 偏差 / 冲突提示。
```

## 反模式

- 派单不带 `tree/task`：代理无法 claim，进展只能靠聊天记录，review 时无法对账。
- 让代理自己猜规格或自己找代码：先给指针，探索交给专门任务。
- 让多个代理改同一批文件：写范围必须互斥，或显式排序。
- 把验收写成“跑一下测试”：必须给出确切命令与包。

## 与 milestone 流程的关系

派单是 milestone 内的执行单位；milestone 收尾时按 `docs/agents/git-history.md` 的清单执行 `make milestone-check` 并线性化历史。
