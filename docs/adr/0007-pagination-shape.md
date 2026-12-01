# 分页形态按资源声明，并以类型阻止静默忽略

FEATURES.md §5.4 原先要求所有列表同时提供 offset 与 cursor 两种形态，但实现只把这项要求写进了一个通用的 Parse 函数：它返回 Limit、Offset、Cursor 三件套，调用方可以只取前两个。结果是 apps、tables、fields、users、groups、tenants、roles、bindings 六类资源收到 cursor 时静默按 offset 返回第一页，客户端会把「第一页」误判为「已到末页」；而 audit 另有一套无签名游标，可被客户端篡改时间戳与 ID。

决定：分页形态由每个资源显式声明，并由类型强制。pagination 提供两个入口——Offset 返回只含 Limit 与 Offset 的请求，Keyset 返回只含 Limit 与 Cursor 的请求——调用方在编译期就拿不到自己不支持的字段。不支持的形态一律返回 422 与 pagination.cursor_unsupported，不做静默降级。响应统一为 Page[T]：offset 模式填 Total，keyset 模式填 NextCursor，由构造函数保证。游标编解码收敛为单一的 HMAC Codec，query 与 audit 共用同一密钥来源。规格侧在 openapi.yaml 为每个列表 operation 标注 x-pagination: offset|keyset|none。

## Consequences

- 六类 offset 资源不再接受 cursor；带旧 audit 游标的请求会失效一次，这是有意的破坏性变更，不保留兼容分支。
- keyset 响应不返回总数，避免把翻页退化成全表 count；需要总数的客户端必须用 offset 形态。
- 不支持的形态在接口层被拒绝，而不是在实现层被忽略；新增列表端点必须先声明形态。
- 游标只有一处实现，密钥只有一处使用点；篡改游标在解码阶段即被拒绝。