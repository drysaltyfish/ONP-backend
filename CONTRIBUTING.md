# 贡献指南（CONTRIBUTING）

本文件面向修改代码的人：如何搭环境、跑测试、通过门禁、提交 PR，以及在 milestone 收尾时更新哪些文档。产品契约与架构背景见 [FEATURES.md](FEATURES.md) 与 [ARCHITECTURE.md](ARCHITECTURE.md)。

## 1. 前置条件

- Go 1.25（`go.mod` 声明的最低版本）
- Docker（可选；仅用于 compose 起 PostgreSQL 或整机验证）
- Python 3（仅用于 `scripts/validate_openapi.py` 与 `scripts/check_conventions.py`）
- 测试不需要本地 PostgreSQL：每个测试进程用 embedded-postgres 起临时库

## 2. 本地开发

```bash
cp .env.example .env     # 填入 JWT_SECRET / CURSOR_SECRET / BOOTSTRAP_ADMIN_PASSWORD
docker compose up -d db  # 只起数据库；也可以连外部 PostgreSQL
go run ./cmd/onp
```

服务默认监听 `LISTEN_ADDR`（`.env` 中为 `:8080`）。首次启动会幂等创建平台管理员。

## 3. 测试

```bash
go test ./internal/<pkg> -count=1   # 改动期先跑受影响包（每个包约 30–90s）
go test ./... -count=1              # 波次/合并前跑全量
```

- 测试统一用 `testutil.Main(m)` 启动 embedded-postgres；不要引入外部数据库依赖。
- 装配只用 `app.Build`，测试用 `testutil.NewStack`/`NewStackWith`；不要重写构造链。
- 不允许通过删测试或放宽断言让门禁变绿。

底层约定：[docs/testing.md](docs/testing.md)、[docs/agents/test-harness.md](docs/agents/test-harness.md)。

## 4. 门禁与命令

| 命令 | 作用 |
|---|---|
| `make spec` | OpenAPI 校验（168 个 operation、46 个 schema、423 个 $ref、x-milestone/x-pagination） |
| `make conventions` | 机械约定门禁：13 条命名检查 + 6 条结构检查（裸 handler / `pagination.Page` 字面量 / `tx.Rollback` 归属 / 同文件重复装配 / 分页形态不得重复声明）+ 文档结构与全量 md 链接 |
| `make harness` | 测试 harness 体量与构造点 ratchet；support 按「被同包 ≥2 个其他测试文件引用的顶层声明」计，与文件名解耦 |
| `make history` | `git log --graph` 并行轨道数检查（≤3） |
| `make fmt-check` / `make mod-check` | `gofmt -l` 与 `go mod tidy -diff` 必须无输出 |
| `make vet` / `make test` / `make test-race` | vet / 默认并发度全量测试 / `-race -p 1`（CI 的 Test 步骤就是它） |
| `make deadcode` | 全程序不可达代码（x/tools deadcode v0.49.0，`-test`；本机无 make 时 `python scripts/deadcode.py`）；分类、误报与允许清单见 [docs/agents/dead-code.md](docs/agents/dead-code.md) |
| `make lint` | golangci-lint v2.5.0（spec D13）；CI 的 lint job 钉同一版本并直接跑 `make lint` |
| `make milestone-check` | 里程碑收尾闸门：spec + harness + conventions + history + fmt-check + mod-check + vet + deadcode + test |

CI（[.github/workflows/ci.yml](.github/workflows/ci.yml)）在**所有分支**的 push 与 PR 上跑同一组 recipe：`spec` / `test` / `milestone` / `history` / `lint` / `image` 六个 job，其中 `test` 额外跑 Dead code 步骤，`milestone` 就是一条 `make milestone-check`；检查项 × 本地 × CI × 是否可绕过的对照表见 [docs/testing.md](docs/testing.md#门禁矩阵票-29-实测2026-12-02)。

## 5. 代码约定

- 单文件 <1000 行；优先可维护性，不为行数增删代码。
- 新增 JSON 端点：handler 返回 `httpx.Result` 并用 `httpx.Endpoint` 注册；错误 `return httpx.Result{}, err`。见 [docs/agents/http-layer.md](docs/agents/http-layer.md)。
- 数据库访问：`db.InTx`/`db.One`/`db.Collect`；不要新增 `isNoRows`/`uniqueConstraint` 副本；`errs.Internal(err)` 有白名单预算。见 [docs/agents/persistence.md](docs/agents/persistence.md)。
- 审计写入：`ports.Auditor.Record(ctx, tx, ev)`，与业务同事务。
- 分页：`pagination.Offset`/`Keyset`/`ForBoth` + `Page[T]`；不支持的形态返回 422。见 [ADR-0007](docs/adr/0007-pagination-shape.md)。
- 默认值：`clock.Or`/`idgen.Or`/`ports.AuditOr`/`ports.AlertOr`，不要在构造函数里复制 `if nil`；没有可用默认的依赖（如 `identity.Deps.Signer`）在构造期失败，不把 nil 留到请求期。
- 新路由必须进入切片的 `Routes()`，并同步 `docs/api/openapi.yaml` 的 operation 与 `x-milestone`；`go test ./internal/app -run TestRoutes` 会做双向差集。
- 不可达代码：合并前跑 `make deadcode`；先分类再删（路由/反射误报或有 ADR 依据的接缝进允许清单，且只减不增）。不要只靠 `unused`/U1000，见 [docs/agents/dead-code.md](docs/agents/dead-code.md)。

## 6. 提交与 PR

- 提交信息用中文 conventional commits：`feat(records): …`、`fix(policy): …`、`docs: …`。
- 一个逻辑单元一个提交；不要在一个提交里混合重构与行为变更。
- PR 描述写清：动机（Why）、行为变化、验证命令与结果、是否触及契约。
- 合并前自检：
  - `make milestone-check`（若这是本 milestone 最后一个 PR，加 `make history` 与历史线性化，见 [docs/agents/git-history.md](docs/agents/git-history.md)）
  - 契约变更同步 `docs/api/openapi.yaml`、`FEATURES.md`、相关 `docs/*.md`
  - 新增/修改公开行为补测试，不放宽既有断言

## 7. Milestone 收尾：文档必须一起更新

每个 milestone 的最后一步除了线性化历史，还要按 [docs/agents/documentation.md](docs/agents/documentation.md) 更新文档金字塔：

1. `README.md`：核心能力、已知限制、快速开始（有变化才改）。
2. `ARCHITECTURE.md`：模块职责、请求流水线、新 ADR。
3. `FEATURES.md` 里程碑矩阵与 `docs/<milestone>-acceptance.md`：范围与验收证据。
4. `CHANGELOG.md`：新增能力与行为变更。
5. `SECURITY.md` / `docs/deployment.md`：安全模型或运维方式变化时。
6. `docs/api/`：契约变化时更新 overview/openapi/routes。
7. 新的长期约定 → `AGENTS.md` 或 `docs/agents/*.md`；新的决策 → `docs/adr/`。

## 8. 求助与边界

- 领域术语先查 [GLOSSARY.md](GLOSSARY.md)。
- 工单与 triage 流程见 [docs/agents/issue-tracker.md](docs/agents/issue-tracker.md)。
- 安全漏洞不要公开提 issue，见 [SECURITY.md](SECURITY.md)。
