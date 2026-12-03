# 不可达代码治理（dead code）

本文件是不可达代码的唯一约定：工具分工、结果分类、允许清单与备选工具的限制都以此为准；改流程先改这里。落地入口是 [scripts/deadcode.py](../../scripts/deadcode.py) 与 [scripts/deadcode-allow.txt](../../scripts/deadcode-allow.txt)。

## 1. 为什么单独一层

现有检查各有盲区，任何单个工具都不能替代全程序可达性：

- **unused（staticcheck U1000，golangci-lint 的 `unused`）只按符号引用计数**：导出的符号只要被任意包引用就算活，未导出符号只在包内计数。「A 调用 B，但 A 本身不可达」的链式死代码，它看不到；导出的死 API 也看不到。
- **`go vet` 只做函数内判定**：`unreachable` 只抓同一函数里永远执行不到的语句，不跨调用链。
- **staticcheck SA4020 只覆盖一种形态**：类型 switch 的不可达分支（重复类型、被前序 case 覆盖）。它是函数内盲区的一小块。
- **`deadcode`（golang.org/x/tools）从根出发做 RTA 全程序可达性分析**：根是生产 `main` 与每个测试二进制，能发现不可达调用链、不可达环、导出但无人调用的 API。代价是它要完整加载并类型检查整个程序，所以单独一个门禁步骤。

## 2. 三层门禁与位置

| 工具 | 覆盖 | 本地入口 | CI 位置 |
|---|---|---|---|
| `go vet`（含 `unreachable`） | 函数内不可达语句、锁拷贝、lostcancel 等 | `go vet ./...` / `make vet` | `test` job 的 Vet；`milestone` 的 `make milestone-check` |
| staticcheck（`checks: [SA*]`，含 **SA4020**） | 类型 switch 不可达分支、废弃 API、丢弃结果等 | `make lint`（golangci-lint v2.5.0） | `lint` job（钉同一版本） |
| `deadcode`（x/tools **v0.49.0**，`-json -test`） | 全程序 RTA 可达性；链式死代码、不可达调用环、导出死 API | `python scripts/deadcode.py` / `make deadcode` | `test` job 的 Dead code；`milestone` 的 `make milestone-check` |

版本钉在 [scripts/deadcode.py](../../scripts/deadcode.py) 一处（与 golangci-lint 的做法一致），不在 CI 或文档里复制。**v0.49.0 是仍声明 `go 1.25` 的最新版**；v0.50.0 起要求 `go 1.26`，`@latest` 会让 CI 在 2 vCPU runner 上偷偷下载新 toolchain，与本仓库钉住的 Go 1.25 门禁不一致。工具用 `go run` 拉取，不属于 `go.mod` 依赖，也不进服务端二进制；离线环境先用 `go mod download` 预热模块缓存。

## 3. `-test` 的语义与覆盖边界

- **带 `-test`**：根 = 生产 `main` + 每个测试二进制。`internal/testutil`、固定时钟、fixture、只被测试调用的构造期 seam 都不会被报。这是刻意的：测试也是代码，测试支撑不是死代码。门禁只报「生产与测试都到不了」的函数。
- **不带 `-test` 的审计（不进 CI）**：`go run golang.org/x/tools/cmd/deadcode@v0.49.0 ./...` 会把只被测试使用的生产 API 也列出来。它回答的是另一个问题——「这个导出 API 是否只有测试在用」——由维护者手工判断，不拿来当门禁（否则 `testutil`、固定 ID/时钟这类合法 seam 会让白名单永久膨胀）。
- **动态派发的极限**：RTA 能跟随函数值、接口与一部分反射，但「路由表藏在字符串键后面由反射调用」这类构造仍可能误报。当前路由表是静态 `httpx.Route` 函数值（`internal/platform/httpx/routes.go`），2026-12-03 实测没有 handler 误报；将来若注册方式变化，按 §4 分类，不要把 handler 删掉。
- **输出协议**：门禁用 `-json` 解析，不解析人类可读文本；JSON 字段（`Funcs[].Name`、`Funcs[].Position.File`）与 x/tools 版本绑定，升级版本后先重跑脚本再合并。`deadcode` 即使有发现也以 0 退出，所以门禁必须解析输出（脚本负责这一点）。

## 4. 发现怎么处置（顺序不能跳）

1. **复核**：先跑一次 `go run golang.org/x/tools/cmd/deadcode@v0.49.0 -whylive=<符号> ./...`，确认它确实没有可达路径，再进入分类。
2. **路由注册 / 反射误报**：确认 handler 的注册点（`httpx.Route`、`Routes()`、`Mount`、chi 路由）。属于动态注册导致的误报 → 进允许清单，写清注册点与原因；**不要删 handler**。
3. **仅测试使用 / 有意保留的接缝**：用不带 `-test` 的审计复核，决定保留就必须有 ADR 或工单依据，然后进允许清单；没有依据就删除。
4. **真死代码**：删除，不用 `//nolint`，不搬到 `_test.go`，也不写一个只为引用它的测试。删除会级联：删掉 A 后，只被 A 调用的 B 也会变成死代码——重跑门禁直到干净。同一 commit 说明删了什么、为什么。
5. 不允许为了让门禁变绿而放宽检查；允许清单只减不增。

## 5. 允许清单

文件：[scripts/deadcode-allow.txt](../../scripts/deadcode-allow.txt)。格式：

```text
<仓库相对路径，正斜杠> <symbol> <理由与依据（ADR/工单/证据）>
```

- `symbol` 与 `deadcode` 输出一致；方法写作 `Type.Method`。
- 门禁要求**每条都被命中**：代码删掉后条目还在 = 陈旧条目 = 失败。因此清单只能缩小。
- 当前为空：2026-12-03 首次实测的 5 处发现都已处置（见 §7），没有需要豁免的条目。

## 6. 备选工具评估（2026-12-03，未采纳）

| 工具 | 事实 | 结论 |
|---|---|---|
| [deadset-go](https://pkg.go.dev/github.com/cplieger/deadset-go) v1.28.3 | README 自述 **GPL-3.0-or-later**、**仅 Linux**、要求 **Go 1.27.1+**；自称 active development，报告结构、退出码与配置键可能在 minor 版本间变化；需要 `deadset.json` 与 `go mod download` 预热，输出 JSON/text/SARIF/GitHub annotations，还能报未使用的参数/字段/interface 方法 | 不引入：平台与 Go 版本都不匹配本仓库（CI 是 Go 1.25、ubuntu-latest，本机是 Windows）；GPL copyleft 需合规审阅；接口未稳定。将来需要 SARIF / 未使用字段报告时再评估 |
| [deadcode-golangci](https://pkg.go.dev/github.com/katbyte/deadcode-golangci) | 预发布：模块是伪版本 `v0.0.0-20260901234047-…`，README 示例要求 golangci-lint **v2.12.2** 与 plugin v0.1.0；要构建 custom golangci-lint 二进制；**GPL-3.0**；`--fix` 会级联删除声明（删除后还可能留下孤儿 import） | 不引入：与本仓库钉住的 golangci-lint v2.5.0 插件接口不匹配；预发布 + 自动删除与「先分类再处理」的流程冲突 |
| x/tools `deadcode` | **BSD-3-Clause**、官方维护；文本/JSON 输出，无内置 allowlist，有发现仍退出 0 | 当前方案；脚本补上解析、分类与允许清单 |

无论选哪个，工具都不得进入服务端二进制；GPL/AGPL 类工具即使只用于 CI，也要先过 [docs/third-party.md](../third-party.md) 的合规判断。**重新评估的触发条件**：需要 SARIF/JSON 报告进代码扫描平台；需要一次扫描同时报未使用参数/字段；`deadcode` 无法处理新的路由注册方式；x/tools 新版本要求超过 CI 的 Go。

## 7. 历史

- **2026-12-03（M2 收尾后）首次接入**：`deadcode -test ./...` 在清理前报 5 处；不带 `-test` 报 75 处（其中 47 处集中在 `internal/testutil`，其余是固定时钟、固定 ID、Nop 实现等只被测试使用的 seam）。
- 处置：删除 `fieldtype.OptionNames`、`link.FieldValidator.Hooks`、`httpx.AuditRequestID`、`records.OperatorRule.TakesRange` 四个陈旧 helper；移除 `reqctx` 的 `AuthEpoch` 上下文写读接缝（`WithAuthEpoch`/`AuthEpoch` 在 `server`、`collab` 与测试里只写不读，令牌纪元校验仍在 `identity.Authenticator`）。没有登记任何允许清单条目。
- 门禁接入 `make deadcode`、`make milestone-check`、`make ci` 与 CI `test` job 的 Dead code 步骤；本机热缓存实测约 4s。
