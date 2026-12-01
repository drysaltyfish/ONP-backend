# 安全（SECURITY）

## 支持范围

当前处于 M2（呈现与协作）：只维护最新发布版本（见 [CHANGELOG.md](CHANGELOG.md)）。历史版本不单独回补安全修复。

## 报告漏洞

请通过 GitHub 仓库的 **Security → Report a vulnerability** 私密报告，不要开公开 issue。报告请包含：受影响版本/commit、复现步骤、影响面（数据、权限、可用性）、可选的修复建议。

## 安全模型（实现现状）

- **认证**：JWT access/refresh；refresh 单次使用并轮换，重放会触发吊销；账号锁定；租户挂起；禁用/改密后授权纪元递增，旧令牌立即失效。
- **授权**：全部在服务端判定；角色 + 绑定 + 应用→表→视图继承；行谓词强制注入；字段读写裁剪；判定缓存有 5 秒兜底并被变更通知即时失效。
- **租户隔离**：`tenant_id` 是硬边界；平台管理员跨租户操作仍写审计。角色与绑定的 `app_id` 必须是同租户的活跃应用：管理写入口在建/改/删角色与建/删绑定前校验归属，跨租户或不存在的应用一律 404 且不落行；`tenant_admin` 作用域只免权限判定、不免这项校验。历史遗留的孤儿行由 `0019_app_scope_cleanup` 迁移清理并记录数量，外键约束留到下一轮。
- **审计**：与业务同事务写入；action 注册表限定可写字段；平台作用域（无租户）的 action 必须显式 `AllowSystem`。
- **密钥**：`JWT_SECRET`、`CURSOR_SECRET` 由环境变量注入，至少 32 字节；游标经 HMAC 签名，篡改在解码阶段即被拒绝。
- **输入**：请求体统一 `UseNumber` 精确解码；写请求有体积上限与 JSON Content-Type 校验；幂等键 24h。
- **上传面（M2）**：`POST /v1/tables/{table_id}/imports` 是 multipart，单独挂在白名单子路由上并跳过全局 `RequireJSON`，但**不跳过认证、授权、限流与租户判定**；体积上限由 `limit.import_file_bytes`（默认 50 MiB）在读取前判定，超限 413 `limit.import_file_exceeded`；上传文件名不参与磁盘路径，只清洗后用于 `Content-Disposition`；导入行数上限 `limit.import_rows`（默认 100,000），超限 422。
- **产物下载（M2）**：产物只有 `GET /v1/artifacts/{artifact_id}/content` 一个入口，Bearer 鉴权 + 租户/归属校验通过后才写第一个字节，跨租户与不存在同为 404 `artifact.not_found`，过期 410 `artifact.expired`；不签发预签名 URL，因此没有「链接泄露即长期可读」的窗口。产物路径由服务端签发的三段 ID 组成（`<tenant>/<job>/<artifact>`），调用方无法影响磁盘位置。
- **共享令牌（M2）**：视图共享令牌只解锁该视图的**可见性与配置**，不放宽记录与字段权限——`GET /v1/shared/views/{token}/records` 仍要求登录（无匿名读），记录权限与行谓词仍按调用者身份判定；令牌只存哈希，明文仅在创建响应出现一次；撤销即时生效（写库 + 授权缓存失效），失效/撤销/过期统一 403 `view.share_token_invalid`。
- **管理动作（M2）**：`POST /v1/admin/search:reindex` 要求 `platform_admin` 作用域并写 `search.reindex` 审计；导入/导出/恢复/共享/reindex 全部登记进审计注册表并与业务同事务写入。
- **搜索面（M2）**：搜索只覆盖调用者可读的文本字段与行谓词内的行，显式指定不可读字段 403 `field.forbidden`；索引只从渲染文本派生，不接受客户端构造的词条。

## 部署加固清单

1. 替换 `docker-compose.yml`/`.env.example` 中的全部默认密钥，使用随机生成值。`ARTIFACT_DIR` 指向持久卷并纳入备份，目录权限只给运行用户（产物是可下载的业务数据）。
2. TLS 在反向代理终止（本服务只监听 HTTP）；限制 `/v1` 的管理面来源。
3. 数据库账号最小权限：应用账号与迁移账号分离，禁用超级用户。
4. 定期备份（`pg_dump`），并验证恢复；审计保留期按合规要求配置。
5. 关注告警表：不可回退错误、写失败、Webhook 连续失败、协同背压都会产生告警事件。
6. 单实例限制：限流与部分缓存为进程内，多实例部署时它们不共享。

## 已知非目标/边界

- 未实现 OIDC（M5）；当前只有本地账号。
- 视图共享令牌不是匿名公开链接：拿不到登录态就无法读取，产品上「分享给外部」仍需账号（见 [docs/views.md](docs/views.md)）。
- 产物在本机磁盘上，磁盘加密与备份加密由部署方负责；本服务不做二次加密（见 [docs/deployment.md](docs/deployment.md)）。
- 无内置 WAF、无 IP 白名单、无字段级加密（数据靠 PostgreSQL 与磁盘加密）。
- 审计导出有同步 CSV 与异步任务两种形态（M2 起）；导出文件由调用方负责保管，产物 7 天后过期。
- 详见 [docs/m1-acceptance.md](docs/m1-acceptance.md) 的“已知限制”。
