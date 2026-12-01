# HTTP 边缘约定

本文件记录长期有效的工程约定，由 refactor-01-http-frame 的决策沉淀而来。新增 HTTP 端点前先读完。

## 1. JSON 端点必须走适配器

    func (s *Service) handleGetApp(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
        app, err := s.GetApp(r.Context(), httpx.PathParam(r, "app_id"))
        if err != nil {
            return httpx.Result{}, err
        }
        return httpx.Result{Status: http.StatusOK, Body: app}, nil
    }

    // 注册：
    r.Get("/apps/{app_id}", httpx.Endpoint(s.handleGetApp))

- 适配器负责错误渲染与 body 编码；handler 只表达「取什么、调谁、返回什么」。
- **每个 handler 必须显式写 Status**（包含 200），不使用零值默认。Status == 0 被当作编程错误：写 500、记 error、触发告警。
- 适配器签名不带 logger：日志与告警来自包级钩子 `httpx.SetLogger` / `httpx.SetAlert`，由 `server.New` 设置一次。Status == 0 时每次请求记一条 error 日志、触发一次告警（source 为 internal.error），不 panic。
- `Result.Body` 为 nil 时只写状态码（如 204），不编码 body。
- 禁止再新增 per-package 的 fail()、decodeX()、xIDOf() 复制品；这些能力已由 httpx 与 pagination 提供。

## 2. 非 JSON 白名单（不进适配器，保持裸 http.HandlerFunc）

| 路由 | 原因 |
|---|---|
| GET /v1/admin/audit/export | 流式 CSV，需要直接写 ResponseWriter |
| GET /v1/artifacts/{artifact_id}/content | 流式下载产物字节，需要直接写 ResponseWriter（`httpx.Route.Stream()`） |
| POST /v1/tables/{table_id}/imports | multipart 上传，不能走 JSON 适配器（`httpx.Route.Multipart(1 GiB)` 只设协议上限；真正的文件上限由 handler 按热配置 `limit.import_file_bytes` 判定并返回 413） |
| GET /v1/collab | WebSocket 升级，连接生命周期长于请求 |
| GET /healthz、GET /readyz | 纯文本探针，位于 platform/server |

### 请求体策略（路由级）

`httpx.Route` 的 `Body` 与 `MaxBody` 决定 `httpx.Mount` 给该路由挂什么中间件，并**发布**给路由链之外的层。
`httpx.Mount` 注册路由的同时把每条路由声明的策略编进 `httpx.PolicyFor` 可查询的匹配表；
`server.New` 不再全局挂 `BodyLimit`/`RequireJSON`，也不再读进程级可变上限，只把组合默认
（`MaxBodyBytes`，1 MiB）通过 `httpx.BodyDefault` 发布到请求上（装在 `/v1` 链首）。
因此一个路由的 body 策略只由路由表描述。

这张策略表**仍是进程级状态**：它是 `Mount` 期写入的进程级快照，`PolicyFor` 在服务期只读。
快照按 `method + path` 去重、先注册者胜——同一进程里挂第二张路由表时，同 `method + path`
的后挂声明会被**忽略**，不会覆盖第一张表。前提是「同一进程只有一个组装点」（所有挂载都来自
同一份路由声明）；测试里多个 `testutil.NewStack` 共享进程却仍正确，正是因为它们声明的是同一张表。
要在同进程挂多张不同路由表，得先把策略表从包级变量改成按路由器实例持有。

| `Body` | 构造 | 媒体类型校验 | 请求体上限 |
|---|---|---|---|
| `BodyJSON`（默认） | `httpx.Post(...)` | 写方法必须是 `application/json`，否则 415 | 路由 `MaxBody`；未设置则用组合默认（`MaxBodyBytes`，1 MiB） |
| `BodyMultipart` | `.Multipart(maxBody)` | 跳过，由 handler 自己解析 | 路由 `maxBody` |
| `BodyStream` | `.Stream()` | 跳过 | 不设上限（不读请求体） |

`Content-Length` 超过上限的请求在读取前直接 413 `request.too_large`；chunked 请求仍由
`http.MaxBytesReader` 在读取时截断。新增非 JSON 端点必须同时登记本表。

**任何在 `/v1` 层读 body 的中间件必须走 `httpx.PolicyFor` + `httpx.LimitedBody` /
`httpx.ReadBody`。** 挂在 `/v1` 上的中间件（幂等层就是其中一个）早于路由自己的闸门，
直接读 `r.Body` 会让字节在上限生效之前进内存。`PolicyFor(r)` 回答「这条路由允许多大的
body」，`ReadBody(r)` 是带 413 语义的整块读，`LimitedBody(r)` 是给流式读用的受限 reader；
`BodyPolicy.Bufferable()` 为假的路由（multipart 上传、stream）一律不许缓冲。

本表是全量口径（五行）。验收文档说的「非 JSON 端点两条」指请求/响应体口径上的那两条
（multipart 上传与流式下载）；CSV 导出、协同 WebSocket 与健康探针同样跳过 JSON 适配器，
但它们的理由在上表的「原因」列里各自不同。

白名单新增需在本文件登记；白名单之外出现裸 handler 视为缺陷。

## 3. 错误

- 错误唯一写出点是 errs.Write；httpx 适配器内部走 errs.LogWrite。日志口径：未 typed 的错误，以及任何渲染为 5xx 的 typed 错误，都记一条 error 并带 code / status / cause；4xx 是业务答案，不进错误日志。
- 服务端错误必须由 errs.IO / errs.Codec / errs.Port / errs.Internal 四个具名构造之一产生，构造点即来源声明（详见 persistence.md §3）。
- 错误响应体固定为 {"error":{code,message,request_id,details}}。
- 错误需要携带响应头时（例如 auth.account_locked 的 Retry-After），放进 errs.Error.Header，由构造点设置。适配器不得按错误码做特判。

## 4. 解码

- 请求体一律 httpx.Decode(w, r, &dst)（w 只用于 413 的路由语义），它统一 UseNumber()：小数、大整数按精确值进入 any 目标，不会被 float64 舍入。
- body 可选（如 `POST /v1/auth/logout`）用 `httpx.DecodeOptional`：空 body 视为「没有 body」，其余语义（UseNumber、单 JSON 值、413）与 `Decode` 完全一致；不要另写 `decodeOptional` 副本。
- WebSocket 帧用 `httpx.DecodeFrame(data, &dst)`：与 `Decode` 共用同一套数字语义（UseNumber、恰好一个 JSON 值），只是不套请求体上限与 413——帧的大小由 `collab.message_bytes` 管。协同通道不得再用裸 `json.Unmarshal` 解帧。
- 因此凡是从 map[string]any 里读数字的生产代码，必须同时接受 json.Number。新增此类读取时用共用辅助函数，不要自己写类型断言。

## 5. 参数与分页

- 路径参数用 httpx.PathParam(r, name)，不再直接写 chi.URLParam。
- 分页解析用 pagination.Offset(...) 或 pagination.Keyset(...)，用哪个由该资源支持的形态决定。不支持 cursor 的资源收到 cursor 必须返回 422 pagination.cursor_unsupported，不得静默按 offset 处理。分页语义属于 pagination 包，httpx 不吸收它。
- 同时支持两种形态的资源用 `pagination.ForBoth`：请求带 cursor 走 keyset 入口，否则走 offset 入口，两者同时出现仍是 422 `validation.invalid`。响应统一由 `pagination.NewOffsetPage` / `NewKeysetPage` / `NewBothPage` / `NewItemsPage` 构造，不手写 `pagination.Page` 字面量。
- 服务层分页入参已迁移到 `pagination.Form`：`OffsetRequest` / `KeysetRequest` / `Both` 各自提供 `Form()`，列表方法返回 `pagination.Page[T]`，切片不再声明自己的 `PageParams`。已迁移：views、audit、notifications、comments；query 用自身 `Request` 携带 `Limit` / `Offset` / `Cursor`，handler 只做 `ForBoth → Request` 的字段搬运、同样没有第二份 `PageParams`，也按已迁移记。对已加载切片开窗用 `pagination.Slice(items, form)`，不要手写 `min` 钳制：越界 offset 是空页而不是 422，total 是整份列表。
- 待迁：identity 的三个列表（`ListTenants` / `ListUsers` / `ListGroups`）、`data.ListApps`、`jobs.List`。判据是服务方法的形状，不是包名：列表方法仍把 `limit` 与 `offset` 作为独立参数（jobs 塞在 `jobs.Filter{Limit, Offset}` 里）、返回 `([]T, int, error)`，调用方拆出两个 int 再拼 `NewOffsetPage`，分页语义就还留了一半在 HTTP 层。迁移终点是「一个分页入参 + `Page[T]` 出参」。
- `Form.Offset` 为 `nil` 表示请求没带 offset 窗口（both 形态停在 keyset 首页，不数 total），指向 0 表示 `?offset=0` 是 offset 窗口；`Form.Keyset` 是解析结果的权威（both 形态下包含「两者都没带」的首页），不要再用 `Offset == nil` 反推形态。
- 默认页大小随租户上限收敛：不带 `limit` 的请求取 `min(pagination.DefaultSize, 有效上限)`，不判上限；只有请求显式传入的 `limit` 超过有效上限才是 422 `limit.page_size_exceeded`（`details.current`/`details.limit` 分别是请求值与有效上限）。所以租户下调 `limit.page_size` 不得让不带 `limit` 的列表请求失败。

## 6. 迁移状态（最终态）

- 九个切片（identity、policy、data、records、query、views、collab、configsvc、audit）全部以 `Routes() []httpx.Route` 表驱动注册；`app.Runtime.Routes()` 汇总成唯一路由表，`server.New` 只按表挂载，不再有手写路由或 per-package `newServer`。
- JSON 端点入口唯一：`httpx.Endpoint` 适配器；解码唯一：`httpx.Decode`（必填 body）与 `httpx.DecodeOptional`（body 真正可选的端点，如 logout）；路径参数唯一：`httpx.PathParam`。
- 分页唯一：`pagination.Offset`、`pagination.Keyset` 与 `pagination.ForBoth`（同时支持两形态的资源）；响应统一用 `pagination.NewOffsetPage` / `NewKeysetPage` / `NewBothPage` / `NewItemsPage` 构造。