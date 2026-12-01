# 第三方依赖与许可

本文件登记**直接依赖**的许可，供合规审阅与升级决策使用；传递依赖以 `go list -m all` 为准，升级时按同一流程补登记。

核对方法：读模块缓存里的 `LICENSE`（`go list -m -f '{{.Dir}}' <module>`），用许可文本首段归类；表内版本与 `go.mod` 一致。核对日期：2026-12-01（M2 收口）。

## 直接依赖

| 模块 | 版本 | 许可 | 用途 |
|---|---|---|---|
| `github.com/fergusstrange/embedded-postgres` | v1.29.0 | MIT | 测试用进程内 PostgreSQL |
| `github.com/go-chi/chi/v5` | v5.2.1 | MIT | HTTP 路由 |
| `github.com/go-ego/gse` | v1.3.3 | Apache-2.0 | 中文分词（M2 搜索，纯 Go） |
| `github.com/golang-jwt/jwt/v5` | v5.2.1 | MIT | JWT |
| `github.com/gorilla/websocket` | v1.5.3 | BSD-3-Clause | 协同 WebSocket |
| `github.com/jackc/pgx/v5` | v5.7.2 | MIT | PostgreSQL 驱动 |
| `github.com/oklog/ulid/v2` | v2.1.0 | Apache-2.0 | ULID |
| `github.com/reearth/ygo` | v1.57.1 | MIT | 字符级 CRDT（M2，纯 Go，仅 import `crdt`） |
| `github.com/xuri/excelize/v2` | v2.10.1 | BSD-3-Clause | xlsx 读写（M2） |
| `golang.org/x/crypto` | v0.48.0 | BSD-3-Clause | bcrypt 等 |
| `gopkg.in/yaml.v3` | v3.0.1 | Apache-2.0 | OpenAPI 解析 |

## M2 新增依赖的额外事实

- `reearth/ygo`：MIT；纯 Go、无 CGO；与 Yjs/yrs 的 V1/V2 update 线格式二进制兼容。模块自带的 `persistence`/`provider`/`cluster` 包没有进入构建图（只 import `crdt`），因此其间接依赖（Redis、SQLite 等）不随二进制分发。
- `go-ego/gse`：Apache-2.0；纯 Go；默认词典通过 `go:embed` 内嵌，二进制约 +10 MB，运行时词典内存 53–132 MiB（`SkipSubSeg` 可降到约 53 MiB）。
- `xuri/excelize/v2`：BSD-3-Clause；选择 v2.10.1 而非 v2.11.x，因为后者要求 Go ≥ 1.26，而本仓库与 CI 固定 Go 1.25。

## 策略

1. 新增直接依赖时，在同一 PR/commit 里补本表一行，并注明是否纯 Go、是否改变二进制体积预期。
2. 许可证为 GPL/AGPL/SSPL 等 copyleft 的依赖不得进入服务端二进制；评估阶段先查许可再引入。
3. 传递依赖升级（`go mod tidy` 连带升级）不需要逐条登记，但里程碑收尾按 `go list -m all` 抽查许可变化。

本文件是工程记录，不构成法律意见。
