# ONP-backend

维枢表格（Online N-Dimensional Platform）后端。M1 提供身份与租户、权限、数据模型、记录与查询、表格视图、实时协同、审计与平台配置。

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

## 文档

- `FEATURES.md`：功能契约
- `docs/api/openapi.yaml`：REST 契约
- `docs/api/collab-protocol.md`：协同协议
- `.scratch/m1-core/spec.md` 与工单：M1 实现依据
