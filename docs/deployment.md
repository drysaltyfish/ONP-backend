# 部署（DEPLOYMENT）

本文件面向运维：如何部署、升级、备份与排查。架构背景见 [ARCHITECTURE.md](../ARCHITECTURE.md)，环境变量以 [.env.example](../.env.example) 为准。

## 1. 拓扑

- 单实例 `onp-backend` + PostgreSQL 16；TLS 建议在反向代理终止。
- 健康检查：`GET /healthz`（存活，迁移失败仍 200）、`GET /readyz`（依赖就绪）。
- 迁移随启动执行；迁移失败不退出进程，readiness 返回 503，便于保留存活状态排查。

## 2. 环境变量

| 变量 | 必填 | 说明 |
|---|---|---|
| `DATABASE_URL` | 是 | PostgreSQL 连接串 |
| `JWT_SECRET` | 是 | access token 签名密钥，≥32 字节 |
| `CURSOR_SECRET` | 是 | 查询游标 HMAC 密钥，≥32 字节；缺失时启动失败 |
| `BOOTSTRAP_ADMIN_USERNAME` | 是 | 初始平台管理员用户名 |
| `BOOTSTRAP_ADMIN_PASSWORD` | 是 | 初始管理员密码，≥12 字符 |
| `BOOTSTRAP_ADMIN_EMAIL` | 否 | 管理员邮箱 |
| `LISTEN_ADDR` | 否 | 监听地址，默认 `:8080` |
| `LOG_LEVEL` | 否 | `debug` / `info` / `warn` / `error` |
| `REQUEST_TIMEOUT_SECONDS` | 否 | 请求级超时，默认 30 |

密钥生成示例：

```bash
openssl rand -base64 48   # JWT_SECRET
openssl rand -base64 48   # CURSOR_SECRET
```

## 3. 使用 Docker Compose 部署

```bash
git clone https://github.com/drysaltyfish/ONP-backend.git
cd ONP-backend
cp .env.example .env
# 编辑 .env：替换 JWT_SECRET / CURSOR_SECRET / BOOTSTRAP_ADMIN_PASSWORD
docker compose up -d
docker compose ps
curl -s http://127.0.0.1:8080/readyz
```

`docker-compose.yml` 中的默认密钥只用于本地体验；生产必须通过 `.env` 或编排平台的 secret 注入。

## 4. 直接运行二进制

```bash
go build -o onp ./cmd/onp
DATABASE_URL='postgres://user:pass@host:5432/onp?sslmode=require' \
JWT_SECRET='...' CURSOR_SECRET='...' \
BOOTSTRAP_ADMIN_USERNAME='admin' BOOTSTRAP_ADMIN_PASSWORD='...' \
./onp
```

或使用 [Dockerfile](../Dockerfile) 自建镜像；镜像内不包含迁移工具，迁移由进程启动时执行。

## 5. 升级与回滚

1. 备份数据库（见下节）。
2. 替换镜像/二进制后重启；启动时自动执行未应用的迁移（迁移只前进，不支持自动回滚）。
3. 检查 `/readyz` 与启动日志中的 `migration failed`；失败时进程保持存活但不可用，需修复后重启。
4. 回滚代码前先确认迁移不可逆：需要恢复备份或手工回滚数据库。

## 6. 备份与恢复

```bash
pg_dump -Fc -f onp-$(date +%F).dump "$DATABASE_URL"
pg_restore -d "$DATABASE_URL" --clean --if-exists onp-2026-12-01.dump
```

- 建议每日全量 + 关键操作前手动备份；备份文件加密存放。
- 审计保留期由配置控制（默认 180 天）；归档策略见审计文档与合规要求。

## 7. 反向代理与安全

- 在代理层终止 TLS，转发到 `127.0.0.1:8080`；保留 `X-Forwarded-For` 供审计 IP 摘要。
- WebSocket（`/v1/collab`）需允许升级并放宽读超时；连接生命周期由服务端管理。
- 管理面（`/v1/admin/*`）限制来源；密钥不要写入镜像或仓库。
- 安全模型与加固清单见 [SECURITY.md](../SECURITY.md)。

## 8. 观测与排障

- 日志为单行 JSON：`http_request` 含 `request_id`、`tenant_id`、`user_id`、状态、耗时、字节数；排障时用 `X-Request-Id` 串联。
- 告警写入 `alerts` 表，并可在管理面查询；不可回退错误、写失败、广播背压都会产生告警。
- 数据库不可用时：`/healthz` 仍 200，`/readyz` 503；不要仅凭存活探针重启。

## 9. 扩容限制（M1）

- 协同广播、限流、部分缓存为进程内单实例实现；多实例部署前需要替换 Publisher 并引入共享限流/缓存。
- 审计/告警清理与迁移使用独立任务；生产建议应用账号与迁移账号分离。
