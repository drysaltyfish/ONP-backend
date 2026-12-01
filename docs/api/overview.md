# API 概览（L3）

本文件是 API 的入口：认证、错误信封、分页、幂等等横切约定，以及指向完整契约的索引。完整字段与响应码以 [openapi.yaml](openapi.yaml) 为准；路由与规格的一致性由 `internal/app/routes_test.go` 保证。

## 1. 基本约定

- Base URL：`/v1`；所有资源 ID 为 ULID，路径表达层级归属。
- 请求/响应均为 `application/json; charset=utf-8`（审计 CSV 导出除外）。
- 写请求带 `Idempotency-Key` 时，24 小时内相同键返回首次结果。
  - 指纹是 method + path + body。不缓冲的 body（multipart 上传、stream）以声明的 `Content-Length` 参与指纹，不做内容哈希；chunked 上传（`Content-Length: -1`）完全不区分内容，同 Key 的第二次上传会拿到第一次的任务，而不是 `idempotency.key_reused`。
- 未知路径返回 `resource.not_found`，方法不允许返回 `method.not_allowed`。

## 2. 认证

```bash
curl -s -X POST http://127.0.0.1:8080/v1/auth/login \
  -H 'content-type: application/json' \
  -d '{"username":"admin","password":"..."}'
```

返回 `access_token` / `refresh_token` / `expires_in`。后续请求使用 `Authorization: Bearer <access_token>`。

- 公开路径：`POST /v1/auth/login`、`POST /v1/auth/refresh`、`GET /v1/collab`（握手自行认证）。
- refresh 轮换：refresh token 单次使用，重放会吊销会话；禁用/改密后旧令牌立即失效。

## 3. 错误信封

所有错误（除 CSV/WS/探针）统一为：

```json
{"error":{"code":"validation.invalid","message":"...","request_id":"...","details":{}}}
```

`details` 在参数校验时通常是 `{"fields":[{"field":"...","reason":"..."}]}`。错误码按域前缀：`auth.*`、`validation.*`、`limit.*`、`pagination.*`、`record.*`、`policy.*`、`internal.*`。

## 4. 分页

分页形态按资源声明（`x-pagination`）：

| 形态 | 资源 | 请求 | 响应 |
|---|---|---|---|
| offset | apps、tables、fields、users、groups、tenants、roles、role-bindings、comments、table history、imports、exports、notifications | `?offset=&limit=` | `items` + `total` |
| both | records、records:query、view records、admin/audit、admin/alerts | `?offset=&limit=` 或 `?cursor=&limit=` | `items` + `total`/`next_cursor` |
| none | 其余端点（含 `records:search`、`records:aggregate`、记录级 history、单资源 GET 如 `GET /jobs/{job_id}`） | 仅 `limit`（若有） | 无翻页游标 |

分组视图（`config.group` 非空）只支持 offset：带 `cursor` 返回 422 `pagination.cursor_unsupported`。

- `limit` 默认 100、上限 1000；租户覆盖只许下调。
- offset-only 资源收到 `cursor` 返回 422 `pagination.cursor_unsupported`；both 资源同时给 `offset` 与 `cursor` 返回 422 `validation.invalid`。
- 游标经 HMAC 签名；篡改/格式错返回 422。详见 [ADR-0007](../adr/0007-pagination-shape.md)。

## 5. 限流

按租户与用户两级限流；超限返回 429 与 `Retry-After`。限额由配置服务热更新。

## 6. 实时协同

`GET /v1/collab` 升级为 WebSocket：握手参数、消息格式、序号与补齐规则见 [collab-protocol.md](collab-protocol.md)。

## 7. 索引

- [openapi.yaml](openapi.yaml)：完整 REST 契约（115 paths / 168 operations，含 `x-milestone`/`x-pagination`；M2 起没有 `x-reason` 残留）。
- [routes.md](routes.md)：不参与 REST 差集的端点（协同、健康探针）与尾斜杠约定。
- [collab-protocol.md](collab-protocol.md)：WebSocket 协议。
- [docs/records.md](../records.md)、[docs/queries.md](../queries.md)、[docs/views.md](../views.md)：写入与读取语义。
- [docs/comments.md](../comments.md)、[docs/crdt.md](../crdt.md)、[docs/lookup.md](../lookup.md)、[docs/search.md](../search.md)：M2 协作与检索。
- [docs/imports-exports.md](../imports-exports.md)、[docs/jobs.md](../jobs.md)：数据进出与异步任务/产物。
