# 不在 REST 差集内的路由

`internal/app/routes_test.go` 是代码路由表与 `docs/api/openapi.yaml` 之间唯一的差集校验点：
把两侧的 method + path 规范化后双向比较，任何一侧多了或少了 operation 都会失败并打印
`METHOD /path` 清单。

本文件记录**刻意不参与该差集**的三个端点，以及「尾斜杠不再被接受」这条路径约定。它是人工维护的
清单，不参与 CI（见 `.scratch/refactor-04-route-table/spec.md` R5）；改动例外时还要同步
`routes_test.go` 里的 `diffExclusions`，那份清单会校验每个例外仍然符合描述，避免例外悄悄失效。

## 规范化规则（门禁如何比较）

两侧都做同样的四步归一，规则也写在 `routes_test.go` 的文件头注释里：

1. method 统一大写；
2. 去掉 `/v1` 版本前缀（路由表里的 `Path` 本来就是相对前缀的，规格里的路径也是）；
3. 任何路径参数名统一成 `{param}`：`/tables/{table_id}/records` 与 `/tables/{id}/records`
   是同一条路由，参数名不属于契约；
4. 去掉尾斜杠。

## 例外清单

| 端点 | 在路由表里 | 在 openapi 的 `paths` 里 | 原因 |
|---|---|---|---|
| `GET /v1/collab` | 是（`AuthNone`） | 否 | WebSocket 握手，不是 REST operation |
| `GET /healthz` | 否 | 是（`x-milestone: true`，`security: []`） | 纯文本存活探针，挂在根路由上 |
| `GET /readyz` | 否 | 是（`x-milestone: true`，`security: []`） | 纯文本就绪探针，挂在根路由上 |

### GET /v1/collab

这是 WebSocket 升级请求，不是一次 JSON 请求/响应：握手在协议升级之前完成全部校验，失败一律返回普通
HTTP 错误且不升级连接。协议（`hello`、`resume`、帧格式、心跳）单独记录在
`docs/api/collab-protocol.md`，`openapi.yaml` 只在 `info.description` 里指路（「实时协同走
WebSocket `/v1/collab`，不在本文件描述」），因此 `paths` 里没有它。

它在路由表里显式标 `AuthNone`：中间件放行之后由端点自己做认证（`Authorization: Bearer` 或查询参数
`access_token`，浏览器无法为 WebSocket 握手设置自定义头），这样「缺令牌 / 令牌无效 / 无权限」都以 403
结束且不升级连接，而不是在中间件层被 401 拦下。它的公开性由 `routes.PublicPaths()` 从 `AuthNone`
派生，不需要额外白名单。

### GET /healthz、GET /readyz

两个都是 `text/plain` 探针：`/healthz` 恒返回 `ok`，`/readyz` 在依赖未就绪时返回 503 加 `not ready`。
它们由 `internal/platform/server` 直接注册在**根路由**上（`/healthz`、`/readyz`，没有 `/v1` 前缀），
因此不在 `app.Runtime.Routes()` 返回的那张以 `/v1` 为界的路由表里；`openapi.yaml` 仍然把
它们写成 `paths` 下的 operation（`security: []`、`x-milestone: true`），因为对运维来说它们是公开契约，
而不是「未到里程碑」的接口。

两侧各有一半，所以差集门禁跳过它们：把它们留在路由表里会破坏「所有路由都在 `/v1` 之下」的约束，
把它们从规格里删掉则丢掉了探针的公开契约。

### 对照：GET /v1/admin/audit/export

它是 JSON 之外的响应（`text/csv`），但**正常参与差集**：它既在 `openapi.yaml` 的 `paths` 里，也在
路由表里，只是响应的媒体类型不同。所以「非 JSON」本身不是例外条件。

## 尾斜杠不再被接受

规范路径以 `docs/api/openapi.yaml` 为准，全部不带尾斜杠。04-01 改成表驱动挂载之前，几个列表根
用 `Route("/x")` + `Get("/")` 的写法注册，实际匹配的是 `/x/`；现在路由表里的路径就是唯一写法，
路由树里不再有带尾斜杠的节点，服务端也没有 `RedirectSlashes` 之类的中间件，所以：

- `GET /v1/apps` —— 正确；
- `GET /v1/apps/` —— 不匹配任何路由，落到 404。

新增或修改路由时：路径相对 `/v1` 书写、不带尾斜杠、以 `/` 开头；路径参数名随意（门禁会把它们归一成
`{param}`），但同一条路径在路由表里只能出现一次。
