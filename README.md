# 网协维枢（ONP）

自托管的多维表格后端：Go 1.25 + PostgreSQL 16，实时协同、细粒度权限与开放 API。

[![CI](https://github.com/drysaltyfish/ONP-backend/actions/workflows/ci.yml/badge.svg?branch=m1-integration)](https://github.com/drysaltyfish/ONP-backend/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.25-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![PostgreSQL](https://img.shields.io/badge/PostgreSQL-16-4169E1?logo=postgresql&logoColor=white)](https://www.postgresql.org)
[![OpenAPI](https://img.shields.io/badge/OpenAPI-3.0-6BA539?logo=openapiinitiative&logoColor=white)](docs/api/openapi.yaml)

网协维枢（Online N-Dimensional Platform）是飞书多维表格类产品的后端实现：应用 → 数据表 → 字段 → 记录 → 视图，外加权限、实时协同、审计与平台配置。当前交付 M1（数据内核与实时协同）。

**一次请求长什么样**

```bash
$ curl -s http://127.0.0.1:8080/healthz
ok

$ curl -s -X POST http://127.0.0.1:8080/v1/auth/login \
    -H 'content-type: application/json' \
    -d '{"username":"admin","password":"<BOOTSTRAP_ADMIN_PASSWORD>"}'
{"access_token":"eyJ...","refresh_token":"...","expires_in":900}
```

## 为什么（Why）

自建多维表格通常卡在三件事：SaaS 的数据主权、权限不够细、二次开发没有稳定契约。ONP 的取舍：

| 维度 | ONP | 典型 SaaS 多维表格 |
|---|---|---|
| 部署 | 单进程 + PostgreSQL，`docker compose` 即起 | 厂商托管 |
| 数据 | 记录存 JSONB，字段/视图/权限/审计都在本地库 | 数据在厂商侧 |
| 权限 | 角色 + 绑定 + 行谓词 + 字段裁剪，全部服务端判定 | 通常按文档/空间 |
| 协同 | WebSocket + 单调表序号，支持断线补齐 | 厂商实现 |
| 契约 | OpenAPI 3.0 + 路由差集门禁，规格与实现不漂移 | 视厂商 |
| 运维 | 单一二进制、迁移随启动执行、结构化日志 | 视厂商 |

**它不是什么**：不是前端应用（无内置 UI），不是通用 BPM，不是图数据库。完整范围见 [FEATURES.md](FEATURES.md)，已完成能力与限制见 [docs/m1-acceptance.md](docs/m1-acceptance.md)。

## 核心能力（M1）

| 能力域 | 已交付 |
|---|---|
| 身份与租户 | 本地登录、refresh 轮换、重放吊销、账号锁定、禁用即时失效、平台管理员引导 |
| 授权 | 系统/自定义角色、用户与组绑定、应用→表→视图继承、行谓词、字段读写裁剪、授权纪元缓存 |
| 数据模型 | 应用/表/字段生命周期、14 类字段、主字段、类型转换、删除归档与恢复、限额 |
| 记录 | 单条/批量/干跑、乐观锁、系统字段、自动编号、唯一、软删除与恢复、逐单元格操作、无空洞序号 |
| 查询 | 嵌套筛选 DSL、类型算子、行谓词强制注入、字段裁剪、3 键排序、offset/cursor、签名游标 |
| 视图 | grid 视图、默认视图、筛选/排序/字段显隐与列宽、个人视图、复制、最后视图保护 |
| 实时协同 | WebSocket 握手、逐单元格广播、LWW/段落合并、幂等 op、断线补齐与快照、背压、撤权关闭 |
| 平台 | 配置热更新/版本回滚、功能开关、限额与用量、限流、审计查询/同步 CSV、告警、健康检查 |
| 关联字段 | link 类型注册、目标校验、悬空摘要、批量 label 补齐、按关联筛选 |

## 快速开始（约 5 分钟）

前置条件：Docker 与 Docker Compose；或 Go 1.25 + 可访问的 PostgreSQL 16。

```bash
git clone https://github.com/drysaltyfish/ONP-backend.git
cd ONP-backend
cp .env.example .env
```

编辑 `.env`：`JWT_SECRET`、`CURSOR_SECRET` 各至少 32 字节，`BOOTSTRAP_ADMIN_PASSWORD` 至少 12 字符。然后启动：

```bash
docker compose up -d
```

确认存活：

```bash
curl -s http://127.0.0.1:8080/healthz
# ok
```

首次启动会用 `BOOTSTRAP_ADMIN_*` 幂等创建平台管理员，随后即可登录：

```bash
curl -s -X POST http://127.0.0.1:8080/v1/auth/login \
  -H 'content-type: application/json' \
  -d '{"username":"admin","password":"替换为你的 BOOTSTRAP_ADMIN_PASSWORD"}'
```

> `docker-compose.yml` 里的默认密钥只用于本地体验；部署前必须替换，见 [docs/deployment.md](docs/deployment.md)。

## 配置

| 变量 | 必填 | 说明 |
|---|---|---|
| `DATABASE_URL` | 是 | PostgreSQL 连接串 |
| `JWT_SECRET` | 是 | 访问令牌签名密钥，≥32 字节 |
| `CURSOR_SECRET` | 是 | 查询游标 HMAC 密钥，≥32 字节；缺失时启动失败 |
| `BOOTSTRAP_ADMIN_USERNAME` / `BOOTSTRAP_ADMIN_PASSWORD` | 是 | 初始平台管理员；密码 ≥12 字符 |
| `BOOTSTRAP_ADMIN_EMAIL` | 否 | 管理员邮箱 |
| `LISTEN_ADDR` / `LOG_LEVEL` / `REQUEST_TIMEOUT_SECONDS` | 否 | 监听地址、日志级别、请求超时 |

完整清单与部署建议见 [.env.example](.env.example) 与 [docs/deployment.md](docs/deployment.md)。

<details>
<summary>技术栈与目录结构</summary>

| 层 | 技术 |
|---|---|
| 语言 | Go 1.25 |
| 数据库 | PostgreSQL 16（记录用 JSONB，迁移随启动执行） |
| HTTP | go-chi/chi v5 + 自建 `httpx` 边缘层 |
| 协同 | gorilla/websocket + `LISTEN/NOTIFY` 事件总线 |
| 认证 | JWT（golang-jwt/jwt v5）+ refresh 轮换 |
| 测试 | `go test` + embedded-postgres（无需外部数据库） |

```text
cmd/onp/                 进程入口
internal/app/            装配根（Build/Run）与端到端用例
internal/platform/       横切能力：httpx、db、errs、pagination、events、server…
internal/identity/       用户、租户、组、会话、令牌
internal/policy/         授权判定、角色与绑定
internal/data/           应用、表、字段
internal/records/        记录写入、序号、广播
internal/query/          读取、筛选 DSL、排序、游标
internal/views/          视图定义与视图取数
internal/collab/         WebSocket 协同通道
internal/audit/          审计与告警
internal/configsvc/      配置、限额、开关、限流
internal/link/           单向关联字段
internal/fieldtype/      字段类型与校验
internal/testutil/       测试装配（Stack/Seed）
docs/                    规格、ADR、工程约定与运维文档
```

</details>

## 已知限制与不做什么

- 协同广播是单实例进程内实现；多实例部署需替换 Publisher（断线补齐仍可兜底）。
- 文本合并为段落级，不是字符级 CRDT；超长文本降级为整块替换。
- 限流与缓存为进程内，多实例为实例数倍。
- 审计导出只有同步 CSV；异步导出（`POST /v1/admin/audit/exports`）属 M2。
- 视图分组、表单、看板/日历/甘特、评论/历史、导入导出、工作流、仪表盘、AI、页面、OIDC 属 M2–M5，未实现。
- 无内置 UI；无多租户计费；无跨区域复制。
- 安全模型、加固清单与漏洞报告方式见 [SECURITY.md](SECURITY.md)。

## 文档导航

| 层级 | 文档 | 读者 |
|---|---|---|
| L1 入口 | [README.md](README.md) | 首次到访、评估者 |
| L2 架构 | [ARCHITECTURE.md](ARCHITECTURE.md) | 准备深入使用或贡献的人 |
| L2 贡献 | [CONTRIBUTING.md](CONTRIBUTING.md) | 贡献者 |
| L3 产品契约 | [FEATURES.md](FEATURES.md) · [docs/m1-acceptance.md](docs/m1-acceptance.md) | 产品、验收、评估者 |
| L3 API | [docs/api/overview.md](docs/api/overview.md) · [openapi.yaml](docs/api/openapi.yaml) · [协同协议](docs/api/collab-protocol.md) | 集成者 |
| L3 数据与读写 | [data-model](docs/data-model.md) · [records](docs/records.md) · [queries](docs/queries.md) · [views](docs/views.md) · [link](docs/link-field.md) · [audit/alerts](docs/audit-alerts.md) | 集成者、贡献者 |
| L3 部署 | [docs/deployment.md](docs/deployment.md) | 运维 |
| L3 测试 | [docs/testing.md](docs/testing.md) | 贡献者 |
| L4 领域语言 | [GLOSSARY.md](GLOSSARY.md) | 所有人 |
| L4 决策 | [docs/adr/](docs/adr/) | 长期维护者、审计者 |
| L4 变更 | [CHANGELOG.md](CHANGELOG.md) | 维护者、升级者 |
| L4 工程约定 | [docs/agents/](docs/agents/) · [docs/agents/documentation.md](docs/agents/documentation.md) | 代理与维护者 |
| L4 历史 | [docs/retro/](docs/retro/) | 维护者 |

## License

当前仓库尚未附带 `LICENSE` 文件，即未选择开源许可证（在补充许可证前按“保留所有权利”处理）。若计划开源，请在发布前添加 `LICENSE`（例如 MIT 或 Apache-2.0）并同步本节的徽章与说明。
