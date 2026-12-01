# ONP-backend

维枢表格（Online N-Dimensional Platform）后端（Go 1.25 + PostgreSQL 16）。M1 提供身份与租户、权限、数据模型、记录与查询、表格视图、实时协同、审计与平台配置。

## 快速开始

```bash
cp .env.example .env
docker compose up -d
curl http://127.0.0.1:8080/healthz
```

首次启动会用 `BOOTSTRAP_ADMIN_*` 幂等创建平台管理员；随后用 `POST /v1/auth/login` 获取令牌。

## 本地开发

```bash
go test ./...        # 单元/集成/契约测试，测试进程内启动 embedded-postgres
go vet ./...
make lint
```

测试统一使用 embedded-postgres，不需要本地 PostgreSQL；生产部署通过 `DATABASE_URL` 连接外部 PostgreSQL。

## 环境变量

| 变量 | 必填 | 说明 |
|---|---|---|
| `DATABASE_URL` | 是 | PostgreSQL 连接串 |
| `JWT_SECRET` | 是 | 访问令牌签名密钥，至少 32 字节 |
| `CURSOR_SECRET` | 是 | 查询游标 HMAC 密钥，至少 32 字节；缺失时启动失败 |
| `BOOTSTRAP_ADMIN_USERNAME` / `BOOTSTRAP_ADMIN_PASSWORD` | 是 | 初始平台管理员，密码至少 12 字符 |
| `BOOTSTRAP_ADMIN_EMAIL` | 否 | 管理员邮箱 |
| `LISTEN_ADDR` / `LOG_LEVEL` / `REQUEST_TIMEOUT_SECONDS` | 否 | 监听地址、日志级别、请求超时 |

## 文档

- `FEATURES.md`：功能契约
- `docs/api/openapi.yaml`：REST 契约
- `docs/records.md`、`docs/queries.md`：记录写入与查询读取的实现说明
- `docs/api/collab-protocol.md`：协同协议
- `GLOSSARY.md` 与 `docs/adr/`：领域术语与架构决策
- `docs/agents/`：HTTP 边缘、测试装配与工单流程的工程约定
