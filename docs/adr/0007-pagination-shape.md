# 分页形态按资源声明，并以类型阻止静默忽略

状态：已采纳（refactor-06）

## 上下文

FEATURES.md §5.4 原写「列表同时支持 offset 与 cursor」，实现只把这句话落进一个通用 Parse 函数：它返回 Limit、Offset、Cursor 三件套，调用方可以只取前两个而把 Cursor 丢掉，编译器不会说什么。后果是 apps、tables、fields、users、groups、tenants、roles、role-bindings 八类 offset 资源收到 `?cursor=` 时静默按 offset 返回第一页，客户端会把「第一页」误判为「已到末页」；响应封装另有六份副本（data/views/query/audit 各一套）；audit 还自带一套无签名游标（audit/model.go:128-136），客户端可以改写时间戳与 ID 来跳过或重复任意行。

## 决定

1. **两个入口取代三件套。** `pagination.Offset(r, provider, tenant)` 返回只含 Limit 与 Offset 的 `OffsetRequest`，`pagination.Keyset(r, provider, tenant)` 返回只含 Limit 与 Cursor 的 `KeysetRequest`。调用方在编译期就拿不到自己不支持的字段，「收下又忽略」在类型上不可表达。
2. **不支持的形态一律拒绝，不静默降级。** offset 资源收到 `cursor`、keyset 资源收到 `offset` 返回 422 `pagination.cursor_unsupported`（`details.fields` 指出参数名）；同时支持两种形态的资源由请求带哪个参数决定入口，两个都给仍是 422 `validation.invalid`，不引入优先级。
3. **响应统一为 `Page[T]{Items, Total *int, NextCursor string}`**，构造函数 `NewOffsetPage` / `NewKeysetPage` / `NewItemsPage` 是唯一构造方式：offset 页只填 Total，keyset 页只填 NextCursor，两者不互相回退。keyset 页不回退去数一遍总数——那会把翻页变成全表 count。
4. **游标只有一套编解码。** `pagination.Codec`（HMAC-SHA256，`v1` 前缀参与签名因此不可降级，密钥来自 `CURSOR_SECRET`）是唯一实现；query 与 audit 只提供各自载荷，不再各自实现编解码。
5. **规格侧显式标注。** openapi.yaml 的每个 operation 声明 `x-pagination: offset|keyset|both|none`，`scripts/validate_openapi.py`（`make spec`）校验枚举与一致性：offset 要声明 limit+offset 且响应含 total；keyset 要 limit+cursor 且响应含 next_cursor、不得含 total；both 三参数齐全且响应含 total 与 next_cursor；none 不得声明 offset/cursor，响应不得含 next_cursor。
6. **FEATURES.md §5.4 改为「按资源声明」**，列出归属，不再写「所有列表同时支持两种」。

与工单的三值枚举相比多了一个 `both`：records 列表、`records:query`、视图取数、admin/audit、admin/alerts 确实同时支持两种形态（工单 A6 还要求它们的 offset 用例语义不变），把它们压成 offset 会让规格与实现不符。`keyset` 目前没有资源，保留给后续新增的列表声明。

当前归属：

| `x-pagination` | 资源 |
|---|---|
| `offset` | apps、tables、fields、users、groups、tenants、roles、role-bindings |
| `both` | records 列表、`records:query`、视图取数 `views/{id}/records`、admin/audit、admin/alerts |
| `none` | 其余非列表端点，以及不分页的小列表 |

## Consequences

- 八类 offset 资源不再接受 cursor；带旧 audit 游标的请求会失效一次（422 `validation.invalid`）。这是有意的破坏性变更，不保留兼容分支：旧游标没有签名，可被客户端篡改，留兼容等于留后门。
- 需要总数的客户端必须用 offset 形态；keyset 形态不返回 total，这是有意的（避免全表 count）。
- 新增列表端点必须先声明形态，否则 `make spec` 失败；标注与参数/响应不一致同样失败，规格因此不能再声明一个实现没做的形态（`x-milestone=false` 保留的 M2 端点只声明契约，不承诺已挂载）。
- 不为 offset 资源补 keyset 是范围决定：那是功能工作，拒绝比假装支持诚实。
- 分页默认值与上限不变：协议上限 1000、默认 100、租户覆盖只许下调（R4）。
- 与 ADR 0005 的关系：0005 定的是记录查询游标的载荷与键集比较语义，仍然有效；0007 把它的编解码抽成共用 Codec，并把它扩展到 audit/alerts（因此改了这两个列表的线上游标格式）。
