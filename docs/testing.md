# 测试策略

本仓库的测试分四层。CI 每次提交跑规格校验、单元测试与集成测试（测试进程内起 embedded-postgres）；契约层由各包的点状断言与 `internal/app` 的路由↔规格双向差集组成，差集门禁已按 ADR-0006 落地，随 `go test ./...` 在 CI 强制。

| 层 | 范围 | 工具 | 门禁 |
|---|---|---|---|
| 规格校验 | `docs/api/openapi.yaml` 语法、`$ref` 完整性、操作完整性 | `scripts/validate_openapi.py` | 必须通过 |
| 单元测试 | 纯函数：DSL→SQL 编译、字段校验、权限判定、合并算法 | `go test` | 必须通过，覆盖率 ≥ 70% |
| 集成测试 | 真实 PostgreSQL：事务、约束、迁移、行级权限、协同序号 | `go test`（每包 TestMain 起 embedded-postgres） | 必须通过 |
| 契约测试 | 挂载路由与 `docs/api/openapi.yaml` 的双向差集（含鉴权一致性） | `internal/app` 的三个 `TestRoutes*` + `scripts/validate_openapi.py` | 已强制（ADR-0006）：进 `go test ./...`，CI 每次提交都跑 |

## 约定

- 测试文件与被测代码同包，命名 `*_test.go`；全部测试共用一个测试二进制，不使用构建标签。
- 集成测试必须自建数据（唯一 tenant），结束清理；禁止依赖共享数据库状态。
- 时间、随机数、ID 生成通过注入的接口获取，测试中用固定实现，保证可重放。
- 协同相关的测试至少覆盖：并发写入同一单元格、断线后 `since=seq` 补齐、序号无空洞。
- 权限相关测试必须包含「越权访问被拒绝」与「字段裁剪不泄露存在性」两类反向用例。

## 测试数据库（embedded-postgres）

- 所有测试（单元、集成、契约）统一使用 `github.com/fergusstrange/embedded-postgres` 在测试进程内启动临时 PostgreSQL；不得依赖外部数据库、共享测试库或 CI 预置实例。
- 生产与部署仍通过 `DATABASE_URL` 连接外部 PostgreSQL；docker-compose 用于本地运行、冒烟与演示，不作为测试依赖。
- 测试 helper 负责：缓存已下载的二进制、随机端口、每个测试包独立实例与数据库、结束后关闭并清理数据目录；测试失败时保留日志便于复现。
- 集成测试仍需自建唯一租户数据并在结束清理；不得依赖实例间共享状态。

## 并发前提与等待预算

`go test ./...` 的包并发度默认等于 `GOMAXPROCS`（`-p` 不显式指定时）。因此同一台机器上最多有 `GOMAXPROCS` 个测试二进制同时运行，而每个二进制都会启动自己的 embedded-postgres，每个 harness 再建一个库并跑一遍迁移。协同类用例断言的是**协议顺序**，不是吞吐，但帧的到达时间由这份负载决定，所以「等帧多久算失败」必须跟并发前提对齐。

实测（16 核 Windows，基线 `b521874`，`-count=1`，默认并发度）：

| 采样 | 结果 |
|---|---|
| `go test ./internal/collab`（单包） | `ok 73.079s`（带 `-v` 时 110.7–116.9s） |
| `go test ./...` 里的 `internal/collab` | `ok 196.0s`–`281.8s`（单包的 2.7–3.9 倍，随同机负载浮动） |
| `go test ./...` 全量 | 30 个有测试的包 + 3 个无测试文件，墙钟 273–357s |
| `internal/app` 的协同帧（同负载） | 一次性 60s 窗口被打穿，用例 65.38s 失败 |
| 门禁报告里的历史红灯 | `internal/collab` 200.524s，两个等帧用例 `read tcp … i/o timeout` |
| 最坏尾延迟（同机另有实验在跑） | 单个 `op_applied` > 80s（同一帧空闲时约 1.1s） |

约定：

1. **等帧预算按 `GOMAXPROCS` 缩放，且有 2 分钟下限**：`max(base × GOMAXPROCS, 2m)`，`base = 10s`（16 核上 160s；2 核 CI runner 上取 2m）。下限是 2026-12-02 加的：CI 只有两个核，只按核数缩放会把预算压到 20s，而同一时间窗口里还要塞下更慢的磁盘、embedded-postgres 启动与 `-race`，于是 `milestone` job 在 `internal/collab` 里红了三个用例。实现在 `internal/collab/handshake_test.go` 的 `waitBudget`（`var wait`）与 `internal/app/m2_harness_test.go` 的 `m2FrameBudget` —— **同一个数字、同一个解释**；测试文件不能被别的包 import，所以是两个文件里的一份规则，不是两份规则。断言不变，被放大的只有「失败前等多久」。`base` 取 10s 是因为尾延迟可以到空闲时的 ~70 倍（实测单个 `op_applied` > 80s），不是 2–3 倍。
2. **socket 读预算必须每次读前重新 arm**：`Dial` 时设一次 `SetReadDeadline` 等于给整条连接一个累计窗口，后续步骤（op 写入、REST 读取、重连）会把预算吃光——`internal/app` 的协同验收就是这么红的。等帧就一次读一次 arm。
3. **覆盖开关**：`ONP_COLLAB_WAIT_TIMEOUT=2m` 可显式覆盖该预算，用于更慢的机器或手工调整 `-p`；覆盖值非法（不是正数 `time.Duration`）会直接 panic，不会静默退回缩放值。
4. **不靠 `-p 1` 掩护**：默认测试门禁不指定 `-p`（见下节），`-p 1` 只出现在 race 门禁；也不通过放宽或删除断言换绿色。
5. **包内不必显式串行化**：`internal/collab` 没有 `t.Parallel`，同一包的用例本来顺序执行；竞争来自跨进程，只能在预算侧吸收。新增重资源用例时沿用上面的预算，不要另写固定超时。

## 本地运行

验收以 **recipe 原文**为准：`make` 不一定装在开发机上（M2 收口那台 Windows 采样机就没有），而 CI 有 make。两列是同一个动作的两种入口，参数与顺序完全一致：

| 目的 | recipe 原文（Makefile 里就是这一行） | 有 make 时 |
|---|---|---|
| 校验 OpenAPI | `python scripts/validate_openapi.py` | `make spec` |
| 格式门禁 | `gofmt -l .`（必须无输出） | `make fmt-check` |
| 依赖门禁 | `go mod tidy -diff`（必须无输出） | `make mod-check` |
| harness 度量 | `go run ./scripts/harnessmetrics` | `make harness` |
| 约定检查 | `python scripts/check_conventions.py` | `make conventions` |
| 历史线性化 | `bash scripts/flatten-history.sh --check` | `make history` |
| 全程序死代码 | `python scripts/deadcode.py`（必须 0 个未登记发现） | `make deadcode` |
| 默认测试门禁 | `go test -timeout 30m ./...` | `make test`（也是 `make milestone-check` 的一步） |
| race 测试门禁 | `go test -race -p 1 -timeout 30m -coverprofile=coverage.out -covermode=atomic ./...` | `make test-race`（CI 的 `Test` 步骤执行的就是它） |

**本地与 CI 跑的是同一条命令。** CI 的 `Test` 步骤不复制 `go test` 参数，而是直接执行 `make test-race`；没有 make 的机器照上表第二列跑同一行 —— 参数只在 Makefile 定义一次，不会漂移。

- `-p`：默认门禁**不指定**，也就是默认并发度 `-p = GOMAXPROCS`——这道门禁本身就是「默认并发度下真绿」；`-p 1` 只出现在 race 门禁，默认门禁没有被它掩护。
- `-timeout 30m`：两边一致；`go test` 默认的 10 分钟在并发负载下对最慢的包不够宽。
- `-race`：只在 race 门禁开，CI 的 `Test` 步骤就是它。

Windows 下 race 门禁需要先把 gcc 放进 PATH，例如 MSYS2 装在 D:/Programs/msys2 时：

```bash
export PATH="/d/Programs/msys2/ucrt64/bin:$PATH"
go test -race -p 1 -timeout 30m -coverprofile=coverage.out -covermode=atomic ./...
```

## 门禁矩阵（票 29 实测，2026-12-02）

同一张表回答三件事：本地跑什么、CI 哪个 job 跑、以及能不能绕过。实测环境：Windows 11 + MSYS bash、16 核、Go 1.27.1（CI 用 Go 1.25）；`make` 不在 PATH 时按第二列的 recipe 原文跑。

| 检查项 | 本地（recipe 原文） | 本分支实测 | CI job | 能否绕过 |
|---|---|---|---|---|
| OpenAPI 契约 | `python scripts/validate_openapi.py` | `paths=115 operations=168 schemas=46 refs=423` → OK | `spec`；`milestone` 再跑一次 | 否：operation / $ref 计数一变就红 |
| gofmt | `gofmt -l .` | 无输出 | `test` 的 Gofmt 步骤；`milestone` 的 fmt-check | 否 |
| 依赖整洁 | `go mod tidy -diff` | 无输出 | `test` 的 Module tidy；`milestone` 的 mod-check | 否 |
| harness ratchet | `go run ./scripts/harnessmetrics` | support=116,391 B（并入集成分支后实测）/ 基线 153,600 B；seams 30/30、duplicates=0 → OK | `test` 的 Test harness ratchet；`milestone` 的 harness | 改文件名不再绕过（票 29 把 support 改成跨测试文件引用口径） |
| 约定门禁 | `python scripts/check_conventions.py` | 27 条检查全 OK（5 条文档/体量 + 13 条命名 + 6 条结构；docs-links 覆盖 62 个 md、0 断链） | `test` 的 Convention gate；`milestone` 的 conventions | 换标识符名不再绕过：3 条结构检查 + 同文件重复装配守门 |
| 历史线性化 | `bash scripts/flatten-history.sh --check` | `graph_columns=10` → **红**（线性化是票 32 的收尾） | `history` job；`milestone` 的 history | 否：直接读 `git log --graph` |
| vet | `go vet ./...` | 无输出 | `test` 的 Vet；`milestone` 的 vet | 否 |
| 全程序死代码 | `python scripts/deadcode.py`（= `make deadcode`，x/tools deadcode v0.49.0，`-json -test`） | 0 个未登记发现；允许清单只减不增 | `test` 的 Dead code；`milestone` 的 `make milestone-check` | 否：新增发现必须分类/删除，见 [docs/agents/dead-code.md](agents/dead-code.md) |
| 默认测试门禁 | `go test -timeout 30m ./...`（= `make test`） | 本票只跑受影响包（并行代理期间不跑全量）：`search` / `policy` / `jobs` / `io` / `app` 单包 `-count=1` 见票 29 回复 | `milestone` job（`make milestone-check` 的一步） | 否：不指定 `-p`，就是默认并发度 `GOMAXPROCS` |
| race 测试门禁 | `make test-race` | 本机无 gcc，未跑（spec §13：CI 已有 `-race -p 1`，本轮不新增本地要求） | `test` 的 Test 步骤 | 否 |
| 覆盖率 | `go tool cover -func=coverage.out` | 由 race 门禁产出 | `test` 的 Coverage gate（< 70% 红） | 否 |
| lint | `golangci-lint run --timeout=10m`（v2.5.0；staticcheck `checks: [SA*]`，含 SA4020） | 版本钉住；本机 Go 1.27 需 `GOTOOLCHAIN=go1.25.5` 才能跑（v2.5.0 内置 x/tools 读不了 1.27 的 export data） | `lint` job（`v2.5.0`，直接 `make lint`） | 否：版本钉住；本地与 CI 同一条 recipe |
| Docker 镜像 | `make image` | 本机无 Docker，未跑 | `image` job | 是：仓库没有 Dockerfile 时自动跳过 |
| 文档链接 | `check_conventions.py` 的 `docs-links` | 62 个 md、0 断链 | `test` / `milestone` | 否：全部 md（以前只查 8 个） |

**触发范围**：`.github/workflows/ci.yml` 的 `push` 不再过滤分支，集成分支的每个提交都会跑；`pull_request` 保留。以前只有 `push: [main]`，`m2-integration` 这类集成分支从未跑过 CI——「门禁守不住质量」的第一层原因就在这里。

**历史 job 现在红是预期的**：本分支 `graph_columns=10`，线性化是票 32 的收尾工作；票 29 保证这一步真的在 CI 里（以前完全不在），票 32 之后转绿。

## 冒烟脚本（curl + jq）

M1/M2 的验收脚本仍是 [docs/m1-acceptance.md](m1-acceptance.md) 与 [docs/m2-acceptance.md](m2-acceptance.md) 里可直接复制的 curl + jq 序列，对着已启动的服务手动跑，不进 CI（CI 的契约门禁由 OpenAPI 校验与路由差集覆盖）。**2026-12-03 决定：暂时保留 curl + jq，不迁移到 Hurl 或 runn。**

理由：这些脚本的读者是验收者，需要「复制即跑」；引入第二种 DSL 或二进制会把版本钉住、许可登记与本地安装再扩一层，而当前收益只是可读性。Hurl/runn 解决的是「场景化 + CI 报告」，不是现在缺的东西。

只有出现下列信号之一，才开票评估迁移（先做 PoC，保留 curl 脚本作 backstop）：

1. **需要 CI 可解析的报告**（JUnit/JSON/SARIF）并把冒烟作为门禁：curl + jq 只能靠 shell 退出码，报告要靠日志拼。
2. **scenario 需要同时断言 DB 状态**：例如「导入回滚后库里没有部分行」，curl 只能看 API，DB 断言要另接 psql，脚本开始跨两套东西。
3. **shell 复用逻辑变得脆弱**：TOKEN 刷新、参数、jq 表达式在多个步骤重复，改一处漏一处。

迁移时的候选顺序：Hurl（文本格式、内建断言与报告）→ runn（Go、可编程、适合复杂场景）。无论选哪个，都要把版本与许可写进 [docs/third-party.md](third-party.md)，并保留 curl 版本；新增/修改验收脚本仍直接写进 `docs/m<n>-acceptance.md`。

## 覆盖率门禁

CI 用 `go tool cover` 汇总，低于 70% 失败；新增包不得低于 60%，否则在 PR 中说明原因。

## 基准与性能

记录查询、权限判定、协同广播三类路径必须有 `Benchmark*`；性能目标见 `FEATURES.md` §6.2，回归超过 20% 视为失败并需说明。

墙钟门限（如 10 万行聚合 p95 ≤ 400 ms）在共享/并行测试环境下不可复现，因此由 `ONP_PERF=1` 显式开启：

```bash
make perf
# = ONP_PERF=1 go test ./internal/query  -run 'P95' -count=1 -v
#   ONP_PERF=1 go test ./internal/search -run 'P95' -count=1 -v
#   go test ./internal/io    -run '^$' -bench BenchmarkImport50k -benchtime=1x
#   go test ./internal/crdt  -run '^$' -bench BenchmarkCRDTMerge -benchtime=1x
#   go test ./internal/views -run '^$' -bench BenchmarkViewGrouped100k -benchtime=1x
```

普通 `go test ./...` 会跳过墙钟用例（`t.Skip` 会在输出里说明原因），避免把机器负载当成回归；CI 与 milestone 收尾在安静环境跑 `make perf` 并把数字写进验收记录。新增性能用例请沿用同一开关。

**不要在后台测试运行期间合并分支或切换工作树**：M2 收口时出现过一次「测试编译时工作树被合并」的半状态采样，`TestRoutes` 报出并不存在的路由差集。合并前先用 `job_output` 收掉后台测试，或等它结束。