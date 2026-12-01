# 表格视图（09）

本文说明 `internal/views` 的接口、配置语义与已知取舍，对应工单
`FEATURES.md` §12「视图」（F-VEW-001～005，M1 仅筛选/排序）。

## 端点

| 方法 | 路径 | 权限 | 说明 |
|---|---|---|---|
| GET | `/v1/tables/{id}/views` | `view:read` | 公共视图 + 调用者的个人视图 |
| POST | `/v1/tables/{id}/views` | `view:manage` | 创建；仅 grid、public/personal |
| GET | `/v1/views/{id}` | `view:read` | 视图详情 |
| PATCH | `/v1/views/{id}` | `view:manage` | 名称 + 出现的配置小节；可选 `version` |
| DELETE | `/v1/views/{id}` | `view:manage` | 软删除；保留至少一个活跃视图 |
| POST | `/v1/views/{id}/duplicate` | `view:manage` | 复制为独立配置 |
| GET | `/v1/views/{id}/records` | `view:read` + `record:read` | 按视图取数，复用 08 的查询管道 |

`/views/{id}/form` 与 `/views/{id}/sharing` 在 M1 **不挂载**（404）：表单视图与视图
共享是 M2。

视图动作由应用/表绑定继承（M1 无视图级绑定）：判定用的资源是无状态的
`policy.Resource{Type: view, TableID: <表>}`，因此 `table:manage` 与 `view:manage`
在系统角色上的既有映射直接生效。

## 数据模型

| 列 | 说明 |
|---|---|
| `id` / `tenant_id` / `table_id` | ULID；跨租户或已删除的行一律 404 |
| `name` | 表内活跃视图名唯一（`lower(name)`，迁移 0009） |
| `type` | 只存 `grid` |
| `visibility` | `public` / `personal` |
| `created_by` | 个人视图的可见性判据 |
| `config` | jsonb：`filter`、`sort`、`fields`、`row_height` |
| `version` | 乐观锁；PATCH 携带不匹配版本返回 409 |
| `deleted_at` | 软删除；不级联记录 |

`config.fields` 是字段显隐与顺序的来源：`{field, hidden, width}`。**未列出的活跃字段默认
可见**（新增字段不会在所有视图里消失），`hidden: true` 的字段不进响应；列宽取值
40–1000，行高 `short`（默认）/ `medium` / `tall`。

## 配置语义

- 创建：不传 `config` 时使用默认配置（全部字段按表序可见、默认排序、行高 short）；
  传了则按传入小节构造，未传的小节取默认值。
- PATCH：**出现的小节整体替换，未出现的小节保持不变**；`null` 清空该小节；
  `name` 与 `config` 相互独立。每次成功更新 `version + 1` 并写审计 `view.update`。
- 校验复用 08：筛选走 `query.ValidateFilter`、排序走 `query.ValidateSort`（深度/节点数/
  算子白名单/值类型/3 键上限），这里只额外限制“字段必须属于本表且未删除”、字段列表
  去重与列宽区间。引用不存在字段返回 422；引用**当前调用者不可读**的字段则允许保存，
  取数时按规格返回 403 `field.forbidden`。
- `group` 非空 → 422 `validation.view_config_unsupported`；`form` 非空同样拒绝；
  `group: []`、`form: {}`、`null` 视为“未提供”并被丢弃；未知小节返回 422
  `validation.invalid`。

## 生命周期

- **默认视图**：通过 `data.Hooks.TableCreated` 在**建表事务内**创建（名称“表格”）。应用的
  默认数据表与显式建表走同一个 `createTableTx`，因此都自动获得默认视图；钩子失败会
  回滚建表。隐式视图不再单独写 `view.create` 审计，由 `table.create` 覆盖。
- **字段重排**：`data.Hooks.FieldsReordered` 在同一事务内把所有视图的字段列表重写为
  新表序，保留每个字段的显隐与列宽，新字段按可见追加，已删除字段的条目丢弃；不递增
  `version`（这是结构变更的机械结果，不是用户编辑，避免在途编辑无故 409）。之后视图
  仍可用 PATCH 独立排序。
- **删除**：软删除；表内只剩一个活跃视图时返回 409 `view.last_view`。
- **复制**：名称加 `" 副本"`（重名时 `" 副本 2"`、`" 副本 3"`…并按 100 字上限截断），配置
  深拷贝，可见性跟随源视图，创建者为调用者。
- **限额**：`limit.view_count`（默认 50，按表计），超限 409 `limit.view_count_exceeded`
  并在 `details` 给出 `resource/current/limit`。
- 写入串行化：每个变更事务先对表行加锁（与建字段/重排同一把锁），名称唯一、限额与
  “最后一个视图”判定不会并发穿透。

## 视图取数

`GET /v1/views/{id}/records`：

1. 定位视图与表（跨租户/已删除 → 404），判定 `view:read`；个人视图对非创建者 404。
2. 视图筛选 → `query.Request.Filter`（与 03 的行谓词在 SQL 里 AND 叠加）；视图排序 →
   `Sort`；视图可见字段集合 → `Mask`（宽松交集，query 再与权限可读字段取交集）。
3. 响应与 08 一致（`items`/`total`/`next_cursor`），额外带 `warnings[]`。

- 隐藏字段不出现，也**不**写入 `fields_omitted`（那是权限信息，视图显隐不是）。
- 视图筛选/排序引用当前调用者不可读字段 → 403 `field.forbidden`（不通过错误差异探测字段）。
- 已删除字段的降级：字段列表条目被忽略、排序键被丢弃、筛选整体丢弃（在 or/not 里裁剪
  单个叶子会改变存储筛选的语义；丢弃只会放宽调用者自己的结果，行谓词仍强制 AND），
  每个受影响的字段产生一条 `warnings[]`：`{field, code: "view.field_deleted", message}`。
- 分页与 08 同一管道，两种形态都支持（规格标注 `x-pagination: both`）：offset 页返回 `total`，
  cursor 页返回 `next_cursor`；`offset` 与 `cursor` 同时出现仍是 422 `validation.invalid`，
  没有优先级。上限取 `limit.page_size`（默认 100、协议上限 1000），租户配置只许下调。
- 游标由共用 HMAC Codec 签名（密钥 `CURSOR_SECRET`）：篡改、跨表、跨排序一律 422。

## 错误码

| 状态 | code | 场景 |
|---|---|---|
| 404 | `resource.not_found` | 跨租户、已删除的视图/表、他人的个人视图、未挂载的表单/共享端点 |
| 403 | `perm.denied` | 缺少 `view:read`/`view:manage`/`record:read` |
| 403 | `field.forbidden` | 视图筛选/排序引用调用者不可读字段 |
| 422 | `validation.view_type_unsupported` | 非 grid |
| 422 | `validation.view_visibility_unsupported` | restricted |
| 422 | `validation.view_config_unsupported` | `group`/`form` 非空 |
| 422 | `validation.invalid` | DSL/排序/字段列表/列宽/行高/未知小节 |
| 409 | `view.last_view` | 删除最后一个活跃视图 |
| 409 | `view.version_conflict` | PATCH 携带过期 `version` |
| 409 | `view.name_conflict` | 表内活跃视图重名 |
| 409 | `limit.view_count_exceeded` | 视图数超限 |

## 接线（root 负责）

```go
viewsSvc := views.New(views.Deps{
    Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc,
    Policy: policySvc, Config: cfgSvc, Records: querySvc,
})
dataSvc.SetHooks(viewsSvc.Hooks()) // 默认视图 + 重排联动，必须在开始服务前调用
// mount: viewsSvc.Mount(v1)
```

`Records` 只需要 `Page(ctx, tableID, query.Request)`，`*query.Service` 已实现。

## 已知限制

- 记录负载是 JSON 对象，字段顺序由 `config.fields` 表达，响应里不重复发送顺序信息。
- 视图配置只有 PATCH，没有“重置为默认”；客户端可发送完整小节覆盖。
- 分组、共享、表单、看板/日历/甘特/画册与视图级权限均为 M2，M1 明确 422/404。
- 取数额外开销是两次主键/索引查询（视图行 + 表行）与一次字段列表查询，不含行扫描；
  08 的 10 万行基准覆盖查询管道本身。
