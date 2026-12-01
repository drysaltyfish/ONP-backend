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
| GET /v1/collab | WebSocket 升级，连接生命周期长于请求 |
| GET /healthz、GET /readyz | 纯文本探针，位于 platform/server |

白名单新增需在本文件登记；白名单之外出现裸 handler 视为缺陷。

## 3. 错误

- 错误唯一写出点是 errs.Write；httpx 适配器内部走 errs.LogWrite（未预期错误仍打 error 日志）。
- 错误响应体固定为 {"error":{code,message,request_id,details}}。
- 错误需要携带响应头时（例如 auth.account_locked 的 Retry-After），放进 errs.Error.Header，由构造点设置。适配器不得按错误码做特判。

## 4. 解码

- 请求体一律 httpx.Decode(w, r, &dst)（w 只用于 413 的路由语义），它统一 UseNumber()：小数、大整数按精确值进入 any 目标，不会被 float64 舍入。
- 因此凡是从 map[string]any 里读数字的生产代码，必须同时接受 json.Number。新增此类读取时用共用辅助函数，不要自己写类型断言。

## 5. 参数与分页

- 路径参数用 httpx.PathParam(r, name)，不再直接写 chi.URLParam。
- 分页解析用 pagination.Offset(...) 或 pagination.Keyset(...)，用哪个由该资源支持的形态决定。不支持 cursor 的资源收到 cursor 必须返回 422 pagination.cursor_unsupported，不得静默按 offset 处理。分页语义属于 pagination 包，httpx 不吸收它。

## 6. 当前迁移状态

refactor-01-http-frame 正在按 data → records → query → views → identity → policy → configsvc → audit 的顺序迁移；未迁移的包在迁移前仍保留旧形状，新代码不要照抄旧形状。