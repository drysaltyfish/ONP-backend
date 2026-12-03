# ONP-backend

## Agent skills

### Issue tracker

issues/tickets 以本地 Markdown 存放在 `.scratch/<feature>/`，只留本地、不推送云端。详见 `docs/agents/issue-tracker.md`。

### Triage labels

沿用五个默认标签：`needs-triage`、`needs-info`、`ready-for-agent`、`ready-for-human`、`wontfix`。详见 `docs/agents/triage-labels.md`。

### Domain docs

single-context：根目录 `GLOSSARY.md` + `docs/adr/`。详见 `docs/agents/domain.md`。

### HTTP edge

JSON 端点必须走 `httpx.Endpoint`，路径参数、解码、分页、错误响应各有唯一入口。详见 `docs/agents/http-layer.md`。

### Persistence

事务、错误映射与审计写入只有一处落点：`db.InTx` / `db.One` / `db.Collect` 与 `ports.Auditor`。详见 `docs/agents/persistence.md`。

### Documentation

文档按金字塔分层（README 入口 → ARCHITECTURE/CONTRIBUTING → docs/* → ADR/CHANGELOG/SECURITY）；每个 milestone 收尾必须按 `docs/agents/documentation.md` 更新。

### Agent delegation

派单必须携带 `tree=<id>; task=<id>`、worktree/分支、写范围、验收命令与合并协议。模板见 `docs/agents/agent-delegation.md`。

### Git history

每个 milestone 的最后一步是把该里程碑的历史扁平化、线性化：`git log --graph` 并行轨道 ≤3、不 squash、保留全部原子提交的 message/author/date。详见 `docs/agents/git-history.md`。

### Test harness

服务装配只有 `app.Build` 一个来源，测试统一用 `testutil.NewStack`。详见 `docs/agents/test-harness.md`。本机没有 `make` 时，直接执行 Makefile 里该 recipe 的原文命令（如 `go test -timeout 30m ./...`、`go run ./scripts/harnessmetrics`、`bash scripts/gate.sh`）。

### Dead code

全程序不可达代码用 `make deadcode`（= `python scripts/deadcode.py`，x/tools deadcode v0.49.0，`-test`）。分类先于处置：路由/反射误报或有 ADR/工单依据的接缝才进 `scripts/deadcode-allow.txt`；真死代码删除。不要只依赖 `unused`/U1000（看不到「A 调用 B，但 A 本身不可达」的链）。详见 [docs/agents/dead-code.md](docs/agents/dead-code.md)。

### Test database

测试（单元、集成、契约）统一使用 **embedded-postgres** 启动临时 PostgreSQL，不依赖外部数据库或共享实例；生产与部署仍通过 `DATABASE_URL` 使用外部 PostgreSQL。详见 `docs/testing.md`。本机没有 `make` 时跑 recipe 原文（`go test -timeout 30m ./...`）；首次运行会下载并解压 embedded-postgres 16.4.0 二进制，属正常，不是卡住。

### Reference material

`docs/reference/feishu-bitable/` 是立项期对飞书多维表格的调研底稿，仅作长期对照参考，**不随实现阶段清理**；正式规格以根目录 `FEATURES.md` 为准。
