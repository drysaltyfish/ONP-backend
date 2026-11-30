# 飞书多维表格（Base）：数据结构与呈现层能力全集

> 采集范围：飞书开放平台 open.feishu.cn 服务端 API 文档（`.md` 直取正文）。所有结论仅以抓取到的一手文档为准；文档未覆盖的能力一律标注「未获取」。
> 采集时间：2026-11-30。抓取方式：`https://open.feishu.cn/document/.../<接口>.md`。

## 0. 文档可达性（实测）

| 文档路径（省略域名与 `.md`） | 状态 |
|---|---|
| `server-docs/docs/bitable-v1/app-table-field/{create,list,update}.md` | 200 |
| `server-docs/docs/bitable-v1/app-table-field/patch.md` | 404（更新字段实为 `PUT .../fields/:field_id`，见 `update.md`） |
| `server-docs/docs/bitable-v1/app-table-view/{create,patch,list,get,delete}.md` | 200 |
| `server-docs/docs/bitable-v1/app-table-record/{list,create,update,batch_create,batch_update,get,delete}.md` | 200 |
| `server-docs/docs/bitable-v1/app-table-record/search.md` | 404；查询记录文档实际位于 `uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/search.md` |
| `server-docs/docs/bitable-v1/app-table-form/*.md` | 404；表单文档实际位于 `uAjLw4CM/.../reference/bitable-v1/app-table-form/{get,patch}.md` |
| `server-docs/docs/bitable-v1/{app-table/list,app-table/create,app-table/batch_create,app/create,app/get,app-dashboard/list,bitable-overview}.md` | 200 |
| `server-docs/docs/bitable-v1/app-table-field/overview.md`、`app-role/list.md`、`app-table-record/batch_get.md` | 404 |

来源：[多维表格概述](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md)（其「方法列表」为全部接口的权威索引）

## 1. 资源模型总览

多维表格 = App（`app_token`）→ 数据表 Table（`table_id`）→ 视图 View（`view_id`）／记录 Record（`record_id`）／字段 Field（`field_id`）；另有仪表盘 Dashboard（`block_id`，以 `blk` 开头）、自定义角色 Role（`role_id`）、协作者 Member（`member_id`）、自动化流程 Workflow（`workflow_id`）。

| 资源 | 关键约束 | 来源 |
|---|---|---|
| App 形态 | Base app（feishu.cn/base）、Base app+wiki node（feishu.cn/wiki）、Base docx block（feishu.cn/docx）、Base sheet block（feishu.cn/sheets） | [概述](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |
| 数据表 Table | 一个 App 至少 1 张表，可多表；`table_id` 在 App 内唯一 | [概述](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |
| 视图 View | 一张表至少 1 个视图，可多个；「数据的汇总和展现形式」 | [概述](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |
| 表单视图 | `form_id` 即当前视图的 `view_id` | [概述](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |
| 字段 Field | 首列为索引字段，`is_primary: true` | [数据结构概述](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/bitable/development-guide/bitable-structure.md) |

### 1.1 field 对象结构

`field_id` / `field_name` / `type`(int) / `description` / `is_primary` / `property`(object，按类型而异) / `ui_type`(string，界面展示类型) / `is_hidden`(boolean)。来源：[数据结构概述](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/bitable/development-guide/bitable-structure.md)

### 1.2 record 对象结构

`record_id` + `fields`(map：字段名 → value，value 可为数字/字符串/布尔/字符串数组/对象数组)；删除返回 `{deleted, record_id}`。来源：[数据结构概述](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/bitable/development-guide/bitable-structure.md)

### 1.3 view 对象结构

`view_id` / `view_name` / `view_type`（默认 `grid`）。来源：[数据结构概述](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/bitable/development-guide/bitable-structure.md)

## 2. 字段类型完整清单（type + ui_type）

文档明确：一个 `type` 可对应多个 `ui_type` 展示形态，`ui_type` 需显式声明。来源：[字段编辑指南·字段的类型 type](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-field/guide.md)

| type | 类型 | ui_type | 关键 property | value 结构 | 单元上限／限制 | 可写接口 |
|---|---|---|---|---|---|---|
| 1 | 文本 / 条码 / 邮箱 | `Text`(默认) / `Barcode` / `Email` | 文本、邮箱为 `null`；条码 `allowed_edit_modes{manual,scan}` | 写入 string，返回 `list<{type,text,token,link,mentionType,mentionNotify,name}>` | 单格 ≤ 100,000 字符 | 可增可改 |
| 2 | 数字 / 进度 / 货币 / 评分 | `Number`(默认) / `Progress` / `Currency` / `Rating` | `formatter`、`currency_code`(25 种)、`min`/`max`、`range_customize`、`rating.symbol` | number | 无 | 可增可改 |
| 3 | 单选 | `SingleSelect` | `options[{name,color}]`，color 取值 0–54 | string（选项名） | 选项总数 ≤ 20,000 | 可增可改 |
| 4 | 多选 | `MultiSelect` | 同上 | `array<string>` | 选项 ≤ 20,000；单格 ≤ 1,000 个选项 | 可增可改 |
| 5 | 日期 | `DateTime` | `date_formatter`、`auto_fill` | number（毫秒时间戳） | 无 | 可增可改 |
| 7 | 复选框 | `Checkbox` | `property` 为 `null` | boolean | 无 | 可增可改 |
| 11 | 人员 | `User` | `multiple`（默认 true） | `list<{id,name,avatar_url,en_name,email}>` | 单格 ≤ 1,000 人；写接口仅接受 `id` | 可增可改 |
| 13 | 电话号码 | `Phone` | `property` 为 `null` | string，正则 `(\+)?\d*` | 长度 ≤ 64 | 可增可改 |
| 15 | 超链接 | `Url` | `property` 为 `null` | `{text, link}` | 无 | 可增可改 |
| 17 | 附件 | `Attachment` | `property` 为 `null` | `list<{file_token,name,type,size,url,tmp_url}>` | 单格 ≤ 100 个附件 | 可增可改 |
| 18 | 单向关联 | `SingleLink` | `table_id`、`multiple` | `{link_record_ids: string[]}` | 单格 ≤ 500 条关联 | 可增可改 |
| 19 | 查找引用 | `Lookup` | `property` 为 `null` | 同公式：`{type,ui_type,value}` | 无 | **只读**：新增/更新字段接口均「不支持 19 查找引用」 |
| 20 | 公式 | `Formula` | `formula_expression`；`type{data_type,ui_property}` | `{type,ui_type,value:list}` | 无 | 可增可改，但**不支持设置/修改公式表达式**；`data_type` 仅当 App `formula_type=2` 才可设 |
| 21 | 双向关联 | `DuplexLink` | `table_id`、`back_field_name`、`multiple` | `{link_record_ids: string[]}` | 单格 ≤ 500 条关联 | 可增可改 |
| 22 | 地理位置 | `Location` | `location.input_type`：`only_mobile`(仅移动端实时定位) / `not_limit` | `{location,pname,cityname,adname,address,name,full_address}` | 无 | 可增可改 |
| 23 | 群组 | `GroupChat` | `multiple`（默认 true） | `list<{name,avatar_url,id}>` | 单格 ≤ 10 个群组 | 可增可改 |
| 24 | 流程 | `Stage` | 未获取（仅读接口） | 未获取 | 不支持写接口新增或编辑，**仅支持读** | 只读 |
| 1001 | 创建时间 | `CreatedTime` | `date_formatter`、`auto_fill` | number（毫秒） | 自动计算 | 可增可改 |
| 1002 | 最后更新时间 | `ModifiedTime` | `date_formatter` | number（毫秒） | 自动计算 | 可增可改 |
| 1003 | 创建人 | `CreatedUser` | `property` 为 `null` | `list<{id,name,avatar_url,en_name,email}>` | 自动计算 | 可增可改 |
| 1004 | 修改人 | `ModifiedUser` | `property` 为 `null` | 同上 | 自动计算 | 可增可改 |
| 1005 | 自动编号 | `AutoNumber` | `auto_serial{type: custom\|auto_increment_number, options[{type: system_number\|fixed_text\|created_time, value}]}` | string | `system_number` 位数 1–9；`fixed_text` ≤ 20 字符 | 可增可改 |
| 3001 | 按钮 | `Button` | 未获取（仅读接口） | 未获取 | 不支持写接口新增或编辑，**仅支持读** | 只读 |

补充：
- 写入接口（新增/更新字段）的可选 type 仅 1/2/3/4/5/7/11/13/15/17/18/20/21/22/23/1001/1002/1003/1004/1005，**不含 19、24、3001**。来源：[新增字段](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/create.md)、[更新字段](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/update.md)
- `property` 为 `null`（无附加属性）的类型：1 文本、1+Email、7、13、15、17、19、1003、1004。来源：[字段编辑指南·字段的属性 property](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-field/guide.md)
- 数字 `formatter` 枚举：`0`、`0.0`、`0.00`、`0.000`、`0.0000`、`1,000`、`1,000.00`、`%`、`0.00%`、`¥`、`¥0.00`、`$`、`$0.00`。来源：[字段编辑指南·数字字段](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-field/guide.md)
- 日期 `date_formatter` 枚举：`yyyy/MM/dd`（默认）、`yyyy-MM-dd HH:mm`、`MM-dd`、`MM/dd/yyyy`、`dd/MM/yyyy`。来源：[新增字段](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/create.md)
- 货币 `currency_code` 支持 CNY/USD/EUR/GBP/AED/AUD/BRL/CAD/CHF/HKD/INR/IDR/JPY/KRW/MOP/MXN/MYR/PHP/PLN/RUB/SGD/THB/TRY/TWD/VND 共 25 种。来源：[新增字段](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/create.md)

### 2.1 索引字段（首列）限制

索引字段 `is_primary: true`，不能被删除、移动或隐藏，且**仅支持** type：1 多行文本、2 数字、5 日期、13 电话号码、15 超链接、20 公式、22 地理位置。来源：[字段编辑指南·索引字段说明](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-field/guide.md)、[新增数据表](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table/create.md)

### 2.2 公式 / 查找引用 的 value 包装

两者 value 统一为 `{type:int, ui_type:string, value:list}`，`type` 复用字段类型枚举（1/2/3/4/5/7/11/13/15/17/18/19/20/21/22/23/1001–1005），`value` 恒为 list 形式。来源：[多维表格记录数据结构·公式或查找引用](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/bitable-record-data-structure-overview.md)

公式表达式格式示例：`bitable::$table[tblNj92WQBAasdEf].$field[fldMV60rYs]*2`（可直接写表达式，但字段写入接口不支持设置表达式）。来源：[新增字段](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/create.md)

## 3. 视图类型

API 层仅定义 5 种视图类型。来源：[新增视图·view_type 可选值](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/create.md)、[列出视图响应](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/list.md)

| API 枚举值 | 名称 | 文档给出的能力说明 |
|---|---|---|
| `grid` | 表格视图 | 默认类型（不填即 grid）；支持「层级结构」设置（`hierarchy_config.field_id`）；可设置隐藏字段 |
| `kanban` | 看板视图 | 文档仅给出类型枚举，未提供配置项说明 |
| `gallery` | 画册视图 | 同上，未提供配置项说明 |
| `gantt` | 甘特视图 | 同上，未提供配置项说明 |
| `form` | 表单视图 | 表单同视图：`form_id` = `view_id`；有独立的表单元数据读写接口（名称/描述/分享/填写次数） |

视图公共等级 `view_public_level`：`Public`（公共视图）、`Locked`（锁定视图）、`Private`（个人视图）+ `view_private_owner_id`。来源：[列出视图](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/list.md)

限制：视图最大 200 个（含公共视图、锁定视图和个人视图）；错误码 `1254101 ViewExceedLimit`。来源：[新增视图·使用限制](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/create.md)

> 日历视图：在本文档集合（视图 create/list/get/patch 及数据结构概述）中**未获取到** `calendar` 等其它视图类型枚举，故不列为 API 能力。来源确认：[新增视图](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/create.md)、[数据结构概述](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/bitable/development-guide/bitable-structure.md)

## 4. 视图级配置能力（PATCH /views/:view_id）

文档暴露的 `property` 只有三项，逐项如下。来源：[更新视图](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/patch.md)

| 配置 | 字段路径 | 结构 | 限制 |
|---|---|---|---|
| 筛选 | `property.filter_info` | `conjunction`：`and`(与，默认) / `or`(或)；`conditions[]`：`field_id` + `operator` + `value`(string，可为数组字符串) | conditions 最大 50 条；条件字段用 **field_id**（与记录查询用 field_name 不同） |
| 字段显隐 | `property.hidden_fields` | `string[]`，字段 ID 列表 | 最大 300 |
| 表格层级结构 | `property.hierarchy_config` | `field_id`：层级结构的关联列 ID | 仅表格视图语义 |
| 视图改名 | `view_name` | 长度 ≤ 100，不为空且不得含 `[` `]` | — |

视图筛选 operator 全集（视图 PATCH 版，无 like/in）：`is` 等于、`isNot` 不等于（不支持日期）、`contains` 包含（不支持日期）、`doesNotContain` 不包含（不支持日期）、`isEmpty` 为空、`isNotEmpty` 不为空、`isGreater` 大于、`isGreaterEqual` 大于等于（不支持日期）、`isLess` 小于、`isLessEqual` 小于等于（不支持日期）。默认 `is`。来源：[更新视图](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/patch.md)

视图检索返回的 `property` 与写入一致，并额外返回 `condition_id`、`field_type`、`condition_omitted`（条件是否缺省）。来源：[检索视图](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/get.md)

**未获取（文档未提供）**：视图级排序（sort）、分组（group）、行高（row_height）、冻结列（freeze）、色块/条件格式（color）、看板分组字段、甘特起止日期、画册封面字段——在 [更新视图](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/patch.md) 与 [检索视图](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/get.md) 的请求/响应字段表中均不存在，无法确认其 API 形态。

## 5. 表单视图（form）

表单元数据：`name`、`description`、`shared`（是否开启分享使表单可填写）、`shared_url`（只读，分享链接）、`shared_limit`（`off` 仅邀请的人可填写 / `tenant_editable` 组织内获得链接的人可填写 / `anyone_editable` 互联网上获得链接的人可填写）、`submit_limit_once`（是否限制填写一次）。

- 读取：`GET /open-apis/bitable/v1/apps/:app_token/tables/:table_id/forms/:form_id`。来源：[获取表单元数据](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-form/get.md)
- 更新：`PATCH` 同名路径，可改 name/description/shared/shared_limit/submit_limit_once；`shared_limit` 仅在 `shared=true` 时可传。来源：[更新表单元数据](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-form/patch.md)
- 表单题目级配置（问题列表、必填、题目描述映射）在本文档集合中**未获取**；仅知字段描述可不同步到表单问题描述：`description.disable_sync`（默认 true）、`description.text`。来源：[新增字段·description](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/create.md)

## 6. 记录读写与批量能力

| 操作 | 接口 | 单次上限 / 关键参数 | 来源 |
|---|---|---|---|
| 列出记录 | `GET .../records` | `page_size` 最大 500（默认 20）；`view_id`、`filter`(公式字符串)、`sort`(JSON 字符串)、`field_names`、`text_field_as_array`、`display_formula_ref`、`automatic_fields` | [列出记录](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/list.md) |
| 查询记录 | `POST .../records/search` | `page_size` 最大 500（默认 20）；`view_id`、`sort[]`(≤100)、`filter{conjunction,conditions}`(conditions ≤ 50，每条 value ≤ 10)、`field_names`(≤200)、`automatic_fields` | [查询记录](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/search.md) |
| 新增记录 | `POST .../records` | 单条 | [新增记录](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-record/create.md) |
| 新增多条 | `POST .../records/batch_create` | **单次最多 1,000 条** | [新增多条记录](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-record/batch_create.md) |
| 更新记录 | `PUT .../records/:record_id` | 增量更新，仅更新传入字段；置空传 `null` | [更新记录](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-record/update.md) |
| 更新多条 | `POST .../records/batch_update` | **单次最多 1,000 条** | [更新多条记录](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-record/batch_update.md) |
| 删除记录 | `DELETE .../records/:record_id` | 单条 | [多维表格概述·方法列表](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |
| 批量删除 | `POST .../records/batch_delete` | 见接口文档 | [多维表格概述·方法列表](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |

关键语义：
- 批量操作单次最高 1,000 条，且**响应是全部成功或全部失败，不存在部分成功**；建议对单一多维表格同时只发起一次写操作。来源：[多维表格概述·使用限制](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md)
- 从其它数据源同步的数据表不支持记录增删改。来源：[新增多条记录·注意事项](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-record/batch_create.md)
- 当 `filter` 或 `sort` 不为空时，请求被视为对全表数据做条件过滤，指定的 `view_id` 被忽略。来源：[查询记录](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/search.md)、[列出记录](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/list.md)
- 查询记录频率限制 20 次/秒；更新多条记录 50 次/秒；字段类接口 10 次/秒。来源：[查询记录](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/search.md)、[更新多条记录](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-record/batch_update.md)、[新增字段](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/create.md)
- 记录总数限制：错误码 `1254103 RecordExceedLimit` 文案为「记录数量超限, 限制20,000条」；但概述称记录上限「不同租户不同，开放平台无额外限制」。两者口径冲突，以租户实际配额为准。来源：[新增多条记录·错误码](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-record/batch_create.md)、[概述·使用限制](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md)

## 7. 筛选：三种形态并存

文档中存在三套筛选表达方式，勿混用：

1. **结构化 filter_info**（记录查询、视图属性）：`{conjunction, conditions[{field_name|field_id, operator, value[]}]}`，conjunction 只有 and/or。来源：[记录筛选参数填写指南](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/record-filter-guide.md)
2. **一层嵌套 children**：`filter.children[]` 可各自带 conjunction，实现 (A or B) and (C or D)；文档明确「目前仅支持使用一层 children，不支持再次嵌套」。来源：[记录筛选参数填写指南·filter 使用示例](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/record-filter-guide.md)
3. **公式字符串**（列出记录的 `filter` 查询参数）：语法 `CurrentValue.[字段名]`（C、V 大写），支持 `=`、`!=`、`>=`、`<=`、`.contains()`、`NOT()`、`AND()`、`OR()`、`TODAY()`、`TODATE()`、`WEEKDAY()`、`DATE()` 等；URL 需编码（`+` → `%2B`）；不支持对「人员」和「关联字段」的属性过滤；长度 ≤ 2,000 字符。来源：[记录筛选的开发指南](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/filter.md)、[列出记录](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/list.md)

排序（记录查询）：`sort[]` 元素 `{field_name, desc}`，≤ 100 项。来源：[查询记录](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/search.md)；列出记录的 `sort` 为 JSON 字符串如 `["字段1 DESC","字段2 ASC"]`，≤ 1,000 字符，不支持含公式/关联字段的表，多条件按顺序逐层排序。来源：[列出记录](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/list.md)

### 7.1 全部 operator

`is`、`isNot`、`contains`、`doesNotContain`、`isEmpty`、`isNotEmpty`、`isGreater`、`isGreaterEqual`、`isLess`、`isLessEqual`、`like`（暂未支持）、`in`（暂未支持）。来源：[记录筛选参数填写指南](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/record-filter-guide.md)

日期字段特殊规则：operator 仅支持 `is`、`isEmpty`、`isNotEmpty`、`isGreater`、`isLess` 五个。来源：[记录筛选参数填写指南·日期字段填写说明](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/record-filter-guide.md)

### 7.2 各字段类型的筛选 value 填写规则

来源：[记录筛选参数填写指南·字段目标值（value）填写说明](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/record-filter-guide.md)

| 字段类型 | value 示例 | 规则 |
|---|---|---|
| 多行文本 / 条码 / 数字 / 货币 / 进度 / 评分 / 电话号码 / 超链接 / 自动编号 | `["23.4"]` 等字符串 | 仅 1 个或 0 个元素；isEmpty/isNotEmpty 时须传 `"value":[]` |
| 单选 / 多选 / 人员 / 双向关联 / 单向关联 / 群组 | `["a","b"]` | is/isNot 须 1 个元素；isEmpty/isNotEmpty 传 `[]`；其他 operator 可多个 |
| 日期 / 创建时间 / 最后更新时间 | `["ExactDate","1702449755000"]` | 毫秒时间戳，可多元素 |
| 复选框 | `["true"]` / `["false"]` | 仅 1 个元素，operator 仅支持 `is` |
| 附件 | `[]` | **仅支持** `isEmpty` / `isNotEmpty` |
| 地理位置 | `["天安门广场，北京市东城区东长安街"]` | 地址文本，1 个元素 |
| 公式 / 查找引用 | — | **暂不支持**作为筛选条件 |

## 8. 数据表 / App 层能力

| 能力 | 文档事实 | 来源 |
|---|---|---|
| 多表 | 一个 App 可含多张表；`POST .../tables/batch_create` 批量建表，`batch_delete` 批量删表 | [概述·方法列表](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |
| 建表时可带初始字段 | `table.fields[]`（1–300 个）+ `default_view_name`；两者都不传则只建含索引字段的空表；传 `default_view_name` 必须同时传 `fields`；建表字段的 `type` 同样不支持 19 | [新增数据表](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table/create.md) |
| 多表批量建 | `tables[].name`，名称 1–100 字符，禁含 `/ \ ? * : [ ]` | [新增多个数据表](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table/batch_create.md) |
| 表元数据 | `table_id`、`name`、`revision`（初始 1，每次修改 +1） | [列出数据表](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table/list.md) |
| 单向关联 | type 18，`table_id` 指定被关联表，`multiple` 控制是否允许多条 | [字段编辑指南](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-field/guide.md) |
| 双向关联 | type 21，额外 `back_field_name` 指定被关联表中对应的回链字段名 | [字段编辑指南](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-field/guide.md) |
| 查找引用 | type 19，本质是公式，只能读、不能通过写接口新增或更新；`display_formula_ref=true` 可按被引用字段格式返回 | [字段编辑指南](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-field/guide.md)、[列出记录](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/list.md) |
| 公式 | type 20，`formula_expression` + `data_type` + `ui_property`；`formula_type=2` 的 App 才支持指定公式数据类型 | [新增字段](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/create.md)、[App 元数据](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app/get.md) |
| 汇总（rollup） | **未获取**：字段类型枚举中无汇总/rollup 类型；字段编辑指南、数据结构概述、记录数据结构三处均未出现 rollup 概念 | [字段编辑指南](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-field/guide.md)、[数据结构概述](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/bitable/development-guide/bitable-structure.md) |
| 仪表盘 | 独立资源 `block_id`（`blk` 开头），可从不同维度统计数据；提供「列出仪表盘」接口 | [概述·仪表盘](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md)、[列出仪表盘](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-dashboard/list.md) |
| 高级权限 | 按数据表/行/列授权；分自定义角色（role）与协作者（member）；`is_advanced` 标记是否开启，`advance_version` 为 v1/v2 | [概述·高级权限](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md)、[App 元数据](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app/get.md) |
| 自动化流程 | 触发条件 + 执行操作，`workflow_id`，可列出 | [概述·自动化流程](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |
| 复制 App | `POST /apps/:app_token/copy` | [概述·方法列表](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |
| App 创建 | `name`(≤255)、`folder_token`、`time_zone`（如 Asia/Macau） | [创建多维表格](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app/create.md) |

## 9. 数量与配额汇总

| 项 | 上限 | 来源 |
|---|---|---|
| 字段数 | 300（其中公式字段最多 100） | [概述·使用限制](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |
| 视图数 | 200 | 同上（另见 [新增视图](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/create.md)） |
| 数据表 + 仪表盘 | 100 | 同上 |
| 高级权限自定义角色 | 30 | 同上 |
| 高级权限协作者 | 200 | 同上 |
| 单次批量记录操作 | 1,000 | 同上 |
| 记录数 | 按租户不同（见第 6 节冲突说明） | 同上 |
| 字段描述 | 见 `description.disable_sync` / `text` | [新增字段](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/create.md) |

## 10. 明确未获取（来源不可达 / 文档未覆盖）

- 视图排序、分组、行高、冻结列、色块/条件格式的 API 字段：**未获取**（视图 PATCH/GET 文档无对应字段）。
- 日历视图、时间线视图等其它视图类型枚举：**未获取**（视图类型枚举只有 grid/kanban/gallery/gantt/form）。
- 汇总（rollup）、引用汇总字段类型：**未获取**（字段枚举与实例数据中均无）。
- 流程（24）、按钮（3001）字段的 property/value 结构：**未获取**（文档仅说明「仅支持读接口」）。
- 看板/甘特/画册视图的专属配置（分组字段、起止日期、封面字段）：**未获取**。
- 表单题目级配置（问题清单、必填、条件逻辑）：**未获取**。
- `www.feishu.cn/base`、`www.feishu.cn/price`、`www.feishu.cn/hc/*` 正文：**未获取（SPA/需登录，RSC 正文不可抓）**。

## 11. 一手来源清单

- 概述与方法列表：https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md
- 数据结构概述：https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/bitable/development-guide/bitable-structure.md
- 记录数据结构：https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/bitable-record-data-structure-overview.md
- 字段编辑指南：https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-field/guide.md
- 字段新增/更新/列出：https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/create.md 、 https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/update.md 、 https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-field/list.md
- 视图新增/更新/列出/检索：https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/create.md 、 https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/patch.md 、 https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/list.md 、 https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/get.md
- 记录查询/列出/批量：https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/search.md 、 https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/list.md 、 https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-record/batch_create.md 、 https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-record/batch_update.md 、 https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-record/update.md
- 筛选指南：https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-record/record-filter-guide.md 、 https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/filter.md
- 数据表：https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table/list.md 、 https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table/create.md 、 https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table/batch_create.md
- App：https://open.feishu.cn/document/server-docs/docs/bitable-v1/app/create.md 、 https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app/get.md
- 仪表盘：https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-dashboard/list.md
- 表单：https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-form/get.md 、 https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-table-form/patch.md
