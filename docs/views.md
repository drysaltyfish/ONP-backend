# 表格视图（06/M2）

本文说明 `internal/views` 的接口、类型矩阵、配置语义、表单配置、分组取数与降级规则，对应
`FEATURES.md` §12「视图」（F-VEW-001～005、F-VEW-008）与 M2 规格 D2.1–D2.4、D2.8。

## 端点

| 方法 | 路径 | 权限 | 说明 |
|---|---|---|---|
| GET | `/v1/tables/{id}/views` | `view:read` | 公共视图 + 调用者的个人视图 |
| POST | `/v1/tables/{id}/views` | `view:manage` | 创建；五种类型、public/personal |
| GET | `/v1/views/{id}` | `view:read` | 视图详情 |
| PATCH | `/v1/views/{id}` | `view:manage` | 名称 + 出现的配置小节；可选 `version` |
| DELETE | `/v1/views/{id}` | `view:manage` | 软删除；保留至少一个活跃视图 |
| POST | `/v1/views/{id}/duplicate` | `view:manage` | 复制为独立配置 |
| GET | `/v1/views/{id}/records` | `view:read` + `record:read` | 按视图取数；分组视图额外返回 `groups` |
| GET | `/v1/views/{id}/form` | `view:read` | 表单配置；无配置返回空字段与默认限制（11 号票） |
| PATCH | `/v1/views/{id}/form` | `view:manage` | 整体替换 `config.form`；只对 `type=form` 生效（11 号票） |
| GET | `/v1/views/{id}/sharing` | `view:manage` | 可见性与主体白名单 |
| PATCH | `/v1/views/{id}/sharing` | `view:manage` | 设置可见性与主体白名单（10 号票） |
| POST | `/v1/views/{id}/sharing/tokens` | `view:manage` | 创建共享令牌（明文只返回一次） |
| DELETE | `/v1/views/{id}/sharing/tokens/{token_id}` | `view:manage` | 撤销共享令牌（即时失效） |
| GET | `/v1/shared/views/{token}/records` | 登录 + `view:read` + 记录/字段权限 | 用令牌按视图取数 |

表单配置端点见下文「表单配置（11）」；公开提交端点属 M3，M2 仍 404。共享与视图级权限见
下文「共享与视图级权限」。

视图动作由应用/表/视图绑定继承。视图判定的资源是
`policy.Resource{Type: view, ID: <view_id>, TableID: <表>, ViewID: <view_id>}`（D2.6）：
应用与表绑定按各自层级覆盖，视图绑定只覆盖它指名的那一个视图；创建与列表没有具体视图，
资源不带 `ViewID`，因此视图绑定不能授予「建视图」。

## 类型矩阵

类型只决定「配置校验规则 + 前端渲染」，**不新增取数端点**（D2.1）：

| `type` | 配置要求 | 说明 |
|---|---|---|
| `grid` | 无额外要求；`group` 仍可配（≤2 个可枚举字段） | 表格视图 |
| `kanban` | `config.group` 恰 1 个 `single_select`/`multi_select` 字段 | 一列一个选项值 |
| `calendar` | `config.date_field` 必填且为 `date` | 按日期铺开 |
| `gantt` | `config.start_field` + `config.end_field` 必填、均为 `date`、且不同 | 起止顺序由前端处理，服务端只校验类型与声明 |
| `form` | `config.form` 必填（对象）：字段属于本表且可必填规则成立、提交限制合法 | 见「表单配置（11）」；公开提交属 M3 |

类型不在白名单 → 422 `validation.view_type_unsupported`（`details.supported` 列出五种）。
视图类型在创建时确定，PATCH 不改类型，因此不会出现「切换类型后残留旧小节」。
`config.form` 是唯一与类型绑定的强制小节：只有 `type=form` 的视图可以携带它，其他类型保存
即 422（见「表单配置（11）」）。

## 数据模型

| 列 | 说明 |
|---|---|
| `id` / `tenant_id` / `table_id` | ULID；跨租户或已删除的行一律 404 |
| `name` | 表内活跃视图名唯一（`lower(name)`，迁移 0009） |
| `type` | `grid` / `kanban` / `calendar` / `gantt` / `form` |
| `visibility` | `public` / `personal` / `restricted`（创建时只接受前两种，`restricted` 由共享端点设置） |
| `created_by` | 个人视图的可见性判据 |
| `config` | jsonb：`filter`、`sort`、`group`、`fields`、`row_height`、`date_field`、`start_field`、`end_field`、`form` |
| `version` | 乐观锁；PATCH 携带不匹配版本返回 409 |
| `deleted_at` | 软删除；不级联记录 |

`config.fields` 是字段显隐与顺序的来源：`{field, hidden, width}`。**未列出的活跃字段默认
可见**（新增字段不会在所有视图里消失），`hidden: true` 的字段不进响应；列宽取值
40–1000，行高 `short`（默认）/ `medium` / `tall`。

## 配置语义

- 创建：不传 `config` 时使用默认配置（全部字段按表序可见、默认排序、行高 short）；
  传了则按传入小节构造，未传的小节取默认值。
- PATCH：**出现的小节整体替换，未出现的小节保持不变**；`null`/`[]`/`{}` 清空该小节；
  `name` 与 `config` 相互独立。每次成功更新 `version + 1` 并写审计 `view.update`。
- 校验顺序固定（错误稳定可复现）：字段列表 → `filter` → `sort` → `row_height` →
  `group` → `form` → 类型规则。任何违规都是 422 `validation.invalid`，且
  `details.fields[0].field` 指向小节（`config.group`、`config.date_field`、
  `config.start_field`、`config.end_field`、`config.form` 等）。
- `group`：最多 2 个字段（与聚合的 `group_by` 上限一致）、不得重复、必须是本表活跃字段、
  且类型可枚举（`text`、`single_select`、`multi_select`、`date`、`checkbox`、`user`、
  `link`、`duplex_link`）。白名单与 03 的聚合分组白名单一致，保存时即拒绝，避免「存得下、
  读不出」。
- `filter`/`sort` 复用 08：筛选走 `query.ValidateFilter`、排序走 `query.ValidateSort`
  （深度/节点数/算子白名单/值类型/3 键上限），这里只额外限制「字段必须属于本表且未删除」、
  字段列表去重与列宽区间。
- 引用**当前调用者不可读**的字段允许保存，取数时按规格返回 403 `field.forbidden`
  （筛选、排序、分组同一码，不通过错误差异探测字段）。
- 未知小节 422 `validation.invalid`。`group` 与 `date_field`/`start_field`/`end_field` 这类
  小节在不相干的类型下只被存储、不产生效果（类型不可变，因此不会互相干扰）；`config.form`
  例外，见「表单配置（11）」。
- `form`：字段条目、必填规则与提交限制见「表单配置（11）」。只有 `type=form` 的视图可以
  携带 `config.form`，其他类型保存即 422 `validation.invalid`（`details.fields[0].field` 为
  `config.form`）。

### 审计

- `view.update` 记录**前后配置差异**（F-VEW-007）：`before_summary` / `after_summary`
  同为 `{table_id, name, version, <小节>…}` 形状，只包含本次写入改动的配置小节，
  未改动的小节不出现；新增的小节只出现在 after 一侧，被清空的小节只出现在 before
  一侧。小节键与 `config` 的成员同名（`filter`、`sort`、`group`、`fields`、
  `row_height`、`date_field`、`start_field`、`end_field`、`form`），值是该侧存储的
  完整小节——审计回答「改了什么」，不是整份配置的副本。
- `PATCH /v1/views/{id}/form` 与 `PATCH /v1/views/{id}` 写同一个 `view.update`
  事件，因此表单写入的前后配置同样可读。
- `view.create` 的 after 是 `{table_id, name, type}`，`view.delete` 的 after 是
  `{table_id, name}`。三个 action 的摘要白名单（`internal/audit/actions.go`）与
  调用点逐项一致：**新增摘要键必须同时扩白名单**，否则 `summarizeValue` 会在落库前
  把它丢掉（票 15 的 `config.write` 与票 20 的 `view.update` 都踩过这一处）。
## 表单配置（11）

表单是视图的一种，`form_id` 即 `view_id`，配置落 `views.config.form`（D2.8）：

```json
{
  "title": "报名",
  "description": "提交后由管理员审核",
  "fields": [
    { "field_id": "f1", "required": true, "hint": "你的名字", "hidden": false, "position": 0 },
    { "field_id": "f2", "required": false, "hidden": true, "position": 1 }
  ],
  "submit_limit": {
    "once_per_identity": true,
    "total": 10,
    "opens_at": "2030-01-01T00:00:00Z",
    "closes_at": "2030-02-01T00:00:00Z"
  }
}
```

- `GET /v1/views/{id}/form`：`view:read` + 可见性（个人视图对非创建者 404，restricted 对非白名单
  403，与视图详情一致）。**没有 `config.form` 的视图返回 200**：`fields: []`、`submit_limit` 为
  默认值（`once_per_identity: false`、`total/opens_at/closes_at: null`），不返回 404。
- `PATCH /v1/views/{id}/form`：`view:manage`。请求体就是整段 `config.form`，因此是**整体替换**
  （未传的成员回到默认值），不是小节增量；`version` 可选，过期返回 409 `view.version_conflict`，
  成功 `version + 1` 并写审计 `view.update`——与视图 PATCH 是同一事件，12 号票的 `view_op` 因此
  把「配置整体」作为载荷。
- **只有 `type=form` 的视图可以携带 `config.form`**；其他类型 `PATCH` 返回 422，诊断
  `details.fields[0].field = config.form`。
- 校验（全部 422 `validation.invalid`）：
  - `fields[].field_id` 必须指向本表**活跃且未删除**的字段；同一字段只能出现一次；
  - `required: true` 只允许可必填字段（`fieldtype` 注册表的 `CanBeRequired`：系统维护的
    `created_time`/`created_by`/`updated_time`/`updated_by`、`auto_number` 与只读 `lookup` 都不允许）；
  - `title` ≤100、`description` ≤1000、`hint` ≤500 字符；未知成员（`config.form.<name>`）拒绝；
  - `submit_limit.total` 为正整数；`opens_at`/`closes_at` 为 RFC 3339 且 `opens_at < closes_at`；
    未知成员（`config.form.submit_limit.<name>`）拒绝；
  - 条目级违规给两个诊断：`config.form`（小节）与 `config.form.fields[i]`（条目），
    `details.field` 为出问题的字段 ID。
- 顺序：`position` 给出时按 `position` 排序，省略时按数组顺序；响应里的 `position` 是最终序号
  （0 起）。字段条目也可以只发字段 id 字符串（06 号票的简写），存储保持简写，读取时渲染为对象。
- 降级：字段被删除 → 条目丢弃并写 `warnings`（`view.field_deleted`）；字段类型不再可必填 →
  报 `view.config_degraded` 并视作非必填。`GET /views/{id}/records` 对同一份配置报告同样的
  warning（表单小节是一种配置小节）。
- 字段重排：`config.form` 随新表序重写——配置过的条目保留 `required`/`hint`/`hidden`，未配置的
  字段按新表序**以 `hidden: true` 补齐**（新增列不会自动出现在表单上），已删除字段的条目丢弃。
- 公开表单属 M3（F-IOF-004/005）：`GET /v1/public/forms/{form_id}` 与
  `POST /v1/public/forms/{form_id}/submissions` 在 M2 不挂载、`/v1` 下返回 404，契约保留
  `x-reason: M3 · F-IOF-004`。`form_id` 与 `view_id` 同值，提交最终写入视图所属表。

## 视图取数

`GET /v1/views/{id}/records`：

1. 定位视图与表（跨租户/已删除 → 404），判定 `view:read`；个人视图对非创建者 404。
2. 视图筛选 → `query.Request.Filter`（与 03 的行谓词在 SQL 里 AND 叠加）；视图排序 →
   `Sort`；视图可见字段集合 → `Mask`（宽松交集，query 再与权限可读字段取交集）；
   分组维度 → `query.Request.GroupOrder`（服务端派生，请求体不携带）。
3. 响应与 08 一致（`items`/`total`/`next_cursor`），额外带 `warnings[]`；分组视图额外带
   `groups[]` 与 `groups_truncated`。
4. 分组视图：`items` 先按分组键（配置顺序，最多 2 维）、再按视图排序、最后按记录 ID
   稳定收尾。分组键的排序表达式是**整个存储 JSON 值** `(data->'<field_id>')`，与 03 的
   聚合桶序同一表达式，因此 `items` 中分组键的首次出现顺序与 `groups` 顺序严格一致
   （多选、复选框、关联这类不可排序字段同样成立）。

`groups` 摘要不是另写的一套统计：它由**同一次聚合编译**产出（同一 `filter`、同一行谓词、
同一字段可读性、同一桶上限 1,000），指标只有 `count`：

```json
{
  "items": [ { "id": "...", "data": { } } ],
  "total": 3,
  "groups": [ { "field_id": "f1", "value": "opt-a", "count": 2 } ],
  "groups_truncated": false,
  "warnings": []
}
```

- 一维分组：`{field_id, value, count}`，`value` 是存储值（单选/人员/关联为 ID 或 ID 数组）。
- 二维分组：`{field_id, value, count}` 指向最外层维度，另带 `key`（`{field_id: value, ...}`）
  标识叶子分组，否则外层一对值无法唯一确定分组。
- 分组键为 null 的行单独成组（`value: null`），与聚合一致。
- 超过 1,000 个分组：摘要被截断并置 `groups_truncated: true`（`items` 不受影响），
  同时写 WARN 日志。
- **分组 + cursor → 422 `pagination.cursor_unsupported`**：分组视图只走 offset 分页，且分组页
  不返回 `next_cursor`（键集游标不携带分组维度，不会交给客户端一个用不了的游标）。
- 分组字段对调用者不可读 → 403 `field.forbidden`。

## 共享与视图级权限（10）

### 可见性矩阵

| `visibility` | 谁可见 | 列表 | 直连 | 绑定能否改变 |
|---|---|---|---|---|
| `public` | 对表有 `view:read` 的调用者 | 出现 | 200 | 不需要 |
| `personal` | 仅创建者 | 只对创建者出现 | 非创建者 404 | **不能**（白名单与视图绑定都不改变） |
| `restricted` | 创建者 + `view_subjects` 白名单（user/group） | 只对可见者出现 | 非白名单 403 `view.forbidden` | 视图绑定只授予 `view:read`/`view:manage`，不改变可见性 |

- 创建时 `visibility` 只接受 `public`/`personal`；`restricted` 通过
  `PATCH /views/{id}/sharing` 设置，且**必须至少一个主体**（否则 422 `validation.invalid`，
  `details.fields[].field=subjects`）。
- 主体类型 `user`/`group`，必须属于本租户：不存在与跨租户给出**同一答案**（422，
  不泄露存在性）。`public`/`personal` 会清空白名单。
- 白名单里的组按当前成员生效（`group_members`）；成员变化走既有 `authz.changed` 使缓存失效。
- 共享变更写审计 `view.share.update` 并广播 `authz.changed`；**不递增** `views.version`
  （共享不是配置编辑，在途 PATCH 不会无故 409）。
- 降级：视图引用的主体被删除后，`restricted` 退化为「创建者与存活主体仍可见，其余不可见」
  （创建者恒可见；删除 A 组不应连带撤销 B 组）。取数仍在 `warnings` 里报 `view.subject_deleted`。

### 视图级绑定（`BindView`）

- 绑定资源类型新增 `view`（`POST /v1/apps/{app_id}/role-bindings` 的 `resource_type=view`）。
- 角色在视图绑定上**只能声明 `view` 家族**，且不能带行谓词/字段权限；否则 422
  `validation.permission_scope`。即使库里有历史数据，求值层也只让视图绑定贡献
  `view:read`/`view:manage`（`grantAllows`/`DescribeGrants` 双保险）。
- `manage` 蕴含 `read`；撤销绑定后**下一个请求**即 403 `perm.denied`（`authz.changed` +
  进程内授权缓存失效，无缓存窗口）。
- 视图绑定不放宽记录权限：`GET /views/{id}/records` 仍要求 `record:read`，行谓词与字段裁剪
  不变。

### 共享令牌

- `POST /views/{id}/sharing/tokens`：随机 32 字节（base64url 43 字符），**只存 SHA-256**；
  明文只在 201 响应出现一次（`{id, token, expires_at}`）。`expires_at` 缺省 30 天，
  过去时间 422 `validation.invalid`。
- `DELETE /views/{id}/sharing/tokens/{token_id}`：写 `revoked_at`，幂等；未知/跨租户 404。
- `GET /shared/views/{token}/records`：
  1. 匿名 → 401（路由要求登录，无匿名读）。
  2. 令牌不存在/撤销/过期/跨租户 → 403 `view.share_token_invalid`（同一答案，不做存在性预言）。
  3. 仍要求调用者 `view:read`；取数走与 `/views/{id}/records` **完全相同**的管线：行谓词、
     字段裁剪、分组摘要、分页一致；无记录读权限 → 403 `perm.denied`。
  4. 令牌**只解锁视图的可见性与配置**：restricted/personal 视图可被令牌读到，但记录与字段
     权限不会因此放宽（D8.3）。
- 撤销/过期即时生效：每个共享请求都查令牌行，没有授权缓存窗口。

## 配置协同（12）

视图配置变更是**独立版本空间**的实时事件（spec D2.9/D5.6），协议细节见
`docs/api/collab-protocol.md`「视图配置通道」：

| 事项 | 规则 |
|---|---|
| 发布点 | `PATCH /v1/views/{id}`、`PATCH /v1/views/{id}/form`、`DELETE /v1/views/{id}` 提交后 |
| 帧 | `view_op{view_id, table_id, version, config, actor_id, at}`、`view_deleted{view_id, table_id, version, actor_id, at}` |
| 载荷 | **整份** `Config`（含表单小节、分组、字段列表），不是增量 |
| 版本 | `views.version` 是唯一序号；PATCH 的 `version` 不匹配仍 409 `view.version_conflict`，且不广播 |
| 不占表序号 | 不写 `operations`、不推进表 `seq`、不进入记录 `resume` 游标 |
| 可见性 | 只投递给对该视图有 `view:read` 且能看见它的订阅者；依据是提交时捕获的可见性快照（含白名单） |
| 补齐 | **快照一致**：服务端不重放视图事件，客户端重连后拉 `GET /v1/views/{id}` 覆盖本地 |
| 背压 | 复用连接限额；视图帧可丢弃（补齐靠快照），丢弃不影响记录 `seq` |

写入串行化与审计不变：变更仍在同一事务里对表行加锁、递增 `version` 并写 `view.update`；
广播在提交之后发出，发布失败只记告警、不回滚。

接缝（装配根负责连接两侧，`internal/views` 不依赖 `internal/collab`）：

- `views.Deps.Sink` / `SetEventSink(views.EventSink)`：提交后发布 `ViewEvent`
  （`EventViewOp` / `EventViewDeleted`，带 `Audience` 快照）；
- `(*views.Service).CanReceiveView(ctx, tenantID, userID, tableID, viewID, audience)`：
  频道投递前的 `view:read` + 可见性判定，任何错误一律 false（fail closed）。

## 降级（warnings）

视图配置引用的字段被删除或类型改变后，取数**不失败**，而是降级并给出 `warnings[]`：

| 情形 | 行为 | warning |
|---|---|---|
| `fields` 条目指向已删字段 | 条目忽略 | `view.field_deleted` |
| `sort` 键指向已删字段 | 键丢弃 | `view.field_deleted` |
| `filter` 引用已删字段 | 整个筛选丢弃（在 or/not 里裁剪叶子会改变语义；行谓词仍强制 AND） | `view.field_deleted` |
| `group` 维度指向已删字段 | 该维度丢弃；全部丢弃时退化为无分组 | `view.field_deleted` |
| `group` 维度类型不再可枚举 | 该维度丢弃并退化为无分组 | `view.config_degraded` |
| `date_field`/`start_field`/`end_field` 指向已删字段 | 该小节忽略 | `view.field_deleted` |
| 类型专属小节字段类型不再是 `date` | 该小节忽略 | `view.config_degraded` |
| `form.fields` 条目指向已删字段 | 条目丢弃（表单读与记录取数都报告） | `view.field_deleted` |
| `form.fields` 条目要求必填但类型不再可必填 | 视作非必填 | `view.config_degraded` |
| `restricted` 视图的白名单主体（用户/组）被删除 | 退化为「创建者 + 仍存在的主体」可见；**不**变成 public（12 号票） | `view.subject_deleted`（`field` 是主体 id） |

每个字段最多一条 warning（同一字段被多个小节引用只报一次）。修复方式是用 PATCH 覆盖对应小节，
修复后取数恢复分组且不再产生 warning。

同一份降级说明也随视图本身返回：`GET /v1/views/{view_id}` 与 `PATCH /v1/views/{view_id}` 的
响应带 `warnings[]`（没有降级时该成员不出现，列表与创建响应不带）。这样客户端在为修复配置而拉取
视图时，看到的正是取数侧报告的同一批降级，而不是从降级的记录读里反推。字段裁剪与配置降级只有
一个出口（`views.EffectiveRead`）：按视图取数、导出列投影与视图详情都取它。

## 分组索引生命周期

分组取数与聚合的排序/分组都用整个 JSON 值，因此需要 `(table_id, (data->'<field_id>'))` 的
表达式 btree。迁移 0012 给当时已存在的字段建了 `gidx_<table>_<field>`；**字段新增、类型转换、
恢复**由 `internal/data` 的字段索引生命周期补建/删除同一 DDL，**删除字段**时随其余索引一起
删除。类型集合与迁移 0012 一致（`single_select`、`date`、`checkbox`、`user`、`link`、
`duplex_link`）：`text` 单元格可能长达 10 万字符，放不进 btree；多值类型已有 GIN 索引。
`internal/views` 不建索引。

## 生命周期

- **默认视图**：通过 `data.Hooks.TableCreated` 在**建表事务内**创建（名称「表格」）。应用的
  默认数据表与显式建表走同一个 `createTableTx`，因此都自动获得默认视图；钩子失败会
  回滚建表。隐式视图不再单独写 `view.create` 审计，由 `table.create` 覆盖。
- **字段重排**：`data.Hooks.FieldsReordered` 在同一事务内把所有视图的字段列表重写为
  新表序，保留每个字段的显隐与列宽，新字段按可见追加，已删除字段的条目丢弃；不递增
  `version`（这是结构变更的机械结果，不是用户编辑，避免在途编辑无故 409）。之后视图
  仍可用 PATCH 独立排序。**重排不改变 `group`**：新增字段不会成为既有分组键（D2.4）。
  `config.form` 同步重写：条目按新表序排列、保留 `required`/`hint`/`hidden`，未配置的字段以
  `hidden: true` 补齐，已删除字段的条目丢弃（表单是唯一不默认带出新列的配置小节）。
- **删除**：软删除；表内只剩一个活跃视图时返回 409 `view.last_view`。
- **复制**：名称加 `" 副本"`（重名时 `" 副本 2"`、`" 副本 3"`…并按 100 字上限截断），配置
  深拷贝（含类型与类型专属小节），可见性跟随源视图，创建者为调用者。
- **限额**：`limit.view_count`（默认 50，按表计），超限 409 `limit.view_count_exceeded`
  并在 `details` 给出 `resource/current/limit`。
- 写入串行化：每个变更事务先对表行加锁（与建字段/重排同一把锁），名称唯一、限额与
  「最后一个视图」判定不会并发穿透。

## 分页

与 08 同一管道：offset 页返回 `total`，cursor 页返回 `next_cursor`；`offset` 与 `cursor`
同时出现仍是 422 `validation.invalid`，没有优先级。上限取 `limit.page_size`（默认 100、
协议上限 1000），租户配置只许下调。游标由共用 HMAC Codec 签名（密钥 `CURSOR_SECRET`）：
篡改、跨表、跨排序一律 422。**分组视图例外：只支持 offset，cursor 一律 422**。

## 错误码

| 状态 | code | 场景 |
|---|---|---|
| 404 | `resource.not_found` | 跨租户、已删除的视图/表、他人的个人视图、未挂载的公开表单端点、未知/跨租户令牌 id |
| 401 | `auth.token_missing` | 匿名访问 `/shared/views/{token}/records` |
| 403 | `perm.denied` | 缺少 `view:read`/`view:manage`/`record:read` |
| 403 | `view.forbidden` | restricted 视图对非白名单主体 |
| 403 | `view.share_token_invalid` | 共享令牌不存在/撤销/过期/跨租户 |
| 403 | `field.forbidden` | 视图筛选/排序/分组引用调用者不可读字段 |
| 422 | `validation.view_type_unsupported` | 类型不在 `grid/kanban/calendar/gantt/form` |
| 422 | `validation.view_visibility_unsupported` | 创建时传 `restricted`（改用共享端点） |
| 422 | `validation.permission_scope` | 视图绑定携带行谓词/字段权限或非 `view` 家族权限 |
| 422 | `validation.invalid` | DSL/排序/字段列表/列宽/行高/未知小节/分组与类型小节/表单配置违规 |
| 422 | `pagination.cursor_unsupported` | 分组视图携带 `cursor` |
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
// 视图 hooks 只是完整 hooks 的一份：app.Build 与 link/search 的 hooks 组合后只安装一次
// （票 08），必须在开始服务前调用。
dataSvc.SetHooks(viewsSvc.Hooks())
// 视图配置协同（12）：collab 频道建好后接上两个方向，views 不 import collab
wireViewCollab(viewsSvc, collabSvc) // SetViewAccess(...) + SetEventSink(...)
// mount: viewsSvc.Mount(v1)
```

`Records` 需要 `Page(ctx, tableID, query.Request)` 与
`Aggregate(ctx, tableID, query.AggregateRequest)`，`*query.Service` 两个都已实现，
因此分组摘要不需要新的装配点。

## 已知限制

- 视图类型创建后不可修改（PATCH 无 `type`）；切换类型需要复制/新建。
- `groups` 的二维形态是「外层 `field_id`/`value` + `key`」，不是嵌套树；前端按 `key` 自行嵌套。
- 分组视图只支持 offset 分页，且分组页不返回 `next_cursor`。
- 摘要与 `items` 是同一行谓词下的两次读（聚合 + 分页），不是同一快照；两者之间发生的写入
  可能使计数与当页行短暂不一致（行谓词与可读性始终一致）。
- 记录负载是 JSON 对象，字段顺序由 `config.fields` 表达，响应里不重复发送顺序信息。
- 视图配置只有 PATCH，没有「重置为默认」；客户端可发送完整小节覆盖。
- 视图配置协同见「配置协同（12）」；共享与视图级权限见「共享与视图级权限」。
- restricted 视图的管理操作同样要求可见：非白名单的 `view:manage` 持有者看不到该视图，
  因而也不能改它的共享（只有创建者与白名单主体可以）；个人视图的管理仍只归创建者。
- 共享令牌没有「列出已签发令牌」的端点：撤销需要创建响应里的 `id`；令牌到期后仍保留行。
- 取数额外开销是两次主键/索引查询（视图行 + 表行）与一次字段列表查询；分组视图再加一次
  聚合（与 03 的基准同路径），不含行扫描。
