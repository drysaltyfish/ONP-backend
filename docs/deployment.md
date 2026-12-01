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
| `ARTIFACT_DIR` | 否 | 异步任务产物根目录，默认 `./data/artifacts`；必须是持久卷，见 §9 |
| `SEARCH_DICT_PATH` | 否 | 搜索业务词典（每行一个词）；词典或分词器变化会改变 `search.model` 并触发重建 |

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

### 8.1 事件投递的异步语义与背压

平台内的事件总线（`internal/platform/events`）把 LISTEN/NOTIFY 的提示派发给进程内 handler：身份与权限
缓存失效、配置热更新、关联修复与协同撤销都挂在这条链上。派发是**异步且有界**的：

- 每个事件 kind 一条有界队列（128）与一个独立消费者。某个 kind 的 handler 变慢只推迟这个 kind，
  既不阻塞其他 kind，也不阻塞 LISTEN 连接本身。
- 队列满时先合并：同租户的提示合并成一条（保留最旧的 `at`、最大的 `version`、`subjects` 取并集）；
  无处合并则丢弃并计数。监听循环**永不等待**消费者。
- 提示可能丢、也可能合并，这是设计而非缺陷：消费者一律以数据库为准。唯一例外是授权失效——见下一条。
- 可观测：`events.Bus.Stats()` 给出每个 kind 的入队/合并/丢弃/处理计数、当前与峰值队列深度，以及
  从事件 `at` 到 handler 完成的 `LastLag`/`MaxLag`。单条事件的延迟超过 5 秒、或队列满，都会记 `Warn`
  日志（`event handler lag exceeds the threshold`）。运营上把 `MaxLag` 当作「撤销与热更新是否及时」的指标。

**授权失效不允许丢**：协同通道收到 `authz.changed`/`auth.changed` 时只把受影响会话标记为待重判并入队，
重判由 4 个固定 worker 在数据库上完成。队列满时标记仍在，1 秒一次的 presence 扫描会重试，直到重判完成；
因此撤销的延迟上限是一个扫描周期加一次重判，而不是「可能永远不生效」。

**视图配置帧**同样在提交之后异步扇出：写请求只入队就返回，单 drainer 按提交顺序交付，待办上限 256，
积压时丢弃并计数（帧可丢，客户端用 `GET /v1/views/{id}` 对齐）。一次配置写的延迟因此与订阅者数解耦；
交付延迟超过 2 秒记 `Warn`。

## 9. 异步任务、产物与内存（M2）

### 9.1 产物目录

- `ARTIFACT_DIR`（默认 `./data/artifacts`）存放导入干跑报告、导出文件与审计导出。路径为
  `<tenant_id>/<job_id>/<artifact_id>`：三段都是服务端签发的 ID，调用方无法影响磁盘位置。
- 该目录**必须是持久卷**并纳入备份：产物是可下载的业务数据，容器重建后丢失会让任务「成功但下载不到」。
- 目录与文件权限：目录 `0750`、文件 `0640`（服务端创建时即如此）。运行用户只需要该目录的读写权限。
- 保留期：产物 7 天（过期下载返回 410 `artifact.expired`），任务记录 30 天。过期清理由维护循环执行，不需要外部定时任务；备份策略应覆盖至少 7 天窗口。
- 容量估算：单次导出约为「行数 × 行宽」；50,000 行 3 列的 xlsx 约数 MB。建议把 `ARTIFACT_DIR` 与数据盘分开监控。

### 9.2 worker 与并发

| 配置键 | 默认 | 说明 |
|---|---|---|
| `jobs.workers` | 2 | 进程内 worker 数（全局，不可按租户覆盖） |
| `jobs.tenant_concurrency` | 1 | 单租户同时执行的导入/恢复数；默认 1 保证大事务不互相锁等待 |
| `limit.import_file_bytes` | 50 MiB | 上传体积上限（可按租户下调） |
| `limit.import_rows` | 100,000 | 单次导入行数上限（可按租户下调） |

调参直觉：worker 数决定「同时有几个导入/导出在跑」，它与数据库连接池（20）和内存一起约束。
`tenant_concurrency` 保持 1 时，单租户的大导入不会和自己的导出抢锁；把 worker 调到 4 以上前，
先确认磁盘 IO 与 PG 的 `max_connections` 够用。

### 9.3 内存预期

- 搜索分词器（`gse`）在进程启动时构建一次并常驻，**约 53–132 MiB**（取决于词典大小与是否加载
  `SEARCH_DICT_PATH` 业务词典）。这是 M2 新增的主要固定内存开销，容器内存下限建议 ≥512 MiB。
- 导入按行流式解析，内存不随行数线性增长；导出同样流式写产物文件。峰值内存主要由分词器与单事务的行缓冲决定。
- 单次 5 万行 CSV 导入（2 列）在本机实测约 24 秒（单事务、`jobs.workers=2`、`tenant_concurrency=1`）；行数与体积上限正是为了让这个窗口可控。

### 9.4 扩容限制

- 协同广播、限流、部分缓存、任务 worker 与产物存储都是**进程内/本机**实现；多实例部署前需要替换
  Publisher、共享限流/缓存，并把产物换成对象存储（否则 A 实例产生的产物在 B 实例下载不到）。
- 任务租约（30 秒）允许 worker 崩溃后被其他进程接手，因此多实例下任务不会永久卡住；但**产物**与
  **广播**仍然依赖单实例假设。
- 审计/告警清理、操作日志清理、关系边修复与迁移都是独立后台动作；生产建议应用账号与迁移账号分离。
