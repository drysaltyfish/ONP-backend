# 多维表格：流程自动化 / AI / 协作与集成 —— 一手资料采集

> 采集日期 2026-11-30。来源仅两类：① open.feishu.cn 文档正文（URL 加 `.md` 直取，可拿到完整 Markdown）；② www.feishu.cn 帮助中心页面（正文为 SPA，但页面内嵌富文本 `window._templateValue` 可解出正文，已在各条标注）。所有数值均照抄原文，未做推测；抓不到的写「未获取」。
>
> 文档路径规律（供后续采集复用）：新版 `https://open.feishu.cn/document/server-docs/docs/bitable-v1/...md` 只覆盖部分接口；大量接口（含高级权限、自动化流程、事件）只在旧版路径 `https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/...md` 或 `https://open.feishu.cn/document/docs/bitable-v1/...md` 下存在。`.../server-docs/docs/bitable-v1/app-role/*.md` 全部 404。

## 0. 官方定位原文（价值主张）

- 「多维表格（Base）是全新的业务管理工具，帮助用户重构工作应用和团队协同模式，高效在线协同数据，随心构建个性化应用……多维表格可以是一个表格，也可以是无数个应用。它拥有强大的底层开放能力，你可以通过多维表格 API 轻松打通内部其他业务系统，让业务数据通畅流转，实时同步。」[多维表格概述](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md)
- 帮助中心口径：「表格形态的在线数据库」，卖点为 **易协作**（多人编辑实时同步、批注讨论、历史记录一键溯源）、**个性化**（丰富字段/视图/仪表盘/插件能力）[快速上手多维表格](https://www.feishu.cn/hc/zh-CN/articles/697278684206)

## 1. 硬性上限（逐条，全部来自官方「使用限制」）

| 资源 | 官方上限 | 备注 | 来源 |
|---|---|---|---|
| 记录 | **不同租户不同，开放平台无额外限制**，需在多维表格数据表 UI 中查看 | 文档未给绝对数字 | [概述·使用限制](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |
| 字段 | **300** | 其中**公式类型字段最多 100** | 同上 |
| 视图 | **200** | 含公共视图、锁定视图、个人视图（故单人在表内可见视图数可能少于 200） | [新增视图](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-table-view/create.md) |
| 数据表 + 仪表盘 | **100**（合计） | — | [概述·使用限制](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md) |
| 高级权限自定义角色 | **30** | — | 同上 |
| 高级权限协作者 | **200** | — | 同上 |
| 批量写记录 | 单次 **1000** 条，且**全成功或全失败**，不存在部分成功 | — | 同上 |
| 并发写 | 「建议对单一多维表格同时只请求**一次** API 写操作」 | 非硬限制，官方稳定性建议 | 同上 |

其它分散出现的数量约束：

- 自定义角色 `table_roles` / `block_roles` 数组各最多 **100** 项；`role_name` 0–100 字符（[新增自定义角色(新版)](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/advanced-permission/base-v2/app-role/create.md)）。
- 高级权限 v1：记录筛选 `conditions` 最多 **100** 条；v2 收紧为最多 **10** 条、`value` 最多 50 项（[v1](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-role/create.md) / [v2](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/advanced-permission/base-v2/app-role/create.md)）。
- 批量新增协作者：`member_list` 单次最多 **100** 个（[批量新增协作者](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-role-member/batch_create.md)）。
- 接口频率：列出自定义角色 20 次/秒；新增/更新角色 10 次/秒；列出自动化流程 20 次/秒；更新流程状态 10 次/秒（各接口文档「基本」表）。

## 2. 高级权限：控制粒度到「行 + 列 + 视图 + 仪表盘 + 字段动作」

官方定义：「高级权限允许用户针对单一数据表设置哪些用户可以查看、编辑指定的行，或是设置针对某用户可以编辑的列。」[高级权限概述](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-role/advanced-permission-guide.md)

### 2.1 粒度矩阵（v2 全量；v1 为子集）

| 粒度 | 可配置项 | v1 | v2 |
|---|---|---|---|
| 数据表 | `table_perm`：0 无权限 / 1 仅可阅读 / 2 可编辑（记录） / 4 可管理（v1 文案为「可编辑字段和记录」） | ✓ | ✓ |
| 记录（行） | `rec_rule.conditions[]` + `conjunction`(and/or) 定义「命中即可读/可编辑」的行 | ✓ | ✓ |
| 记录（行）·反向 | `other_perm`：未命中 `rec_rule` 的行 0 禁止查看 / 1 仅可阅读 | ✓ | ✓ |
| 记录（行）·二段规则 | `other_rec_rule`：未命中 `rec_rule` 的行再给一段可读范围；两段都不命中则禁止阅读 | ✗ | ✓（需 `advance_version=v2`） |
| 字段（列） | `field_perm`：v1 为 1 可阅读 / 2 可编辑；**v2 为 1 可阅读 / 2 可添加 / 3 可编辑**，且「未设置的字段默认无权限」 | ✓ | ✓ |
| 字段动作 | `field_action_rules`：`select_option_edit`（能否增删改单/多选选项）、`attachment_export`（能否导出附件）；仅单/多选与附件字段 | ✗ | ✓ |
| 视图 | `view_perm` 1 可阅读 / 2 可编辑；`view_rules` 按 `view_id` 逐视图授权（0 无权限 / 1 可阅读） | ✗ | ✓ |
| 仪表盘 | `block_roles`：`block_id` + `block_perm` 0 无权限 / 1 可阅读 | ✓（v1 请求体已含） | ✓ |
| 增删记录 | `allow_add_record` / `allow_delete_record`（仅 `table_perm=2` 生效，默认 true） | ✓ | ✓ |

### 2.2 关键事实与坑

- **两个版本并存**：`GET /open-apis/bitable/v1/apps/:app_token` 返回 `is_advanced`（是否开启）与 `advance_version`（`v1`/`v2`），v2 才有 `other_rec_rule`、`view_rules`、`field_action_rules`。新版接口路径为 `/open-apis/base/v2/apps/:app_token/roles`（注意是 `base/v2`，不是 `bitable/v1`）。[获取多维表格元数据](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app/get.md) / [新增自定义角色(新版)](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/advanced-permission/base-v2/app-role/create.md)
- 新版自述增量：「相较于旧版接口，新版自定义角色接口支持高级权限 2.0 版本新增的权限点位，包括更精细的行级别权限控制、多维表格的复制、导出点位的控制等。」（同上）
- **开启方式**：通过 [更新多维表格元数据](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app/update.md) 开启；开启有延迟，立即调用会报 `OperationTypeError`，需重试。[高级权限概述](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-role/advanced-permission-guide.md)
- **顺序约束**：必须先建自定义角色，再加协作者。
- **协作者身份≠云文档协作者**：「高级权限的协作者与云文档权限协作者为不同权限身份，添加高级权限协作者之后……建议再通过 增加协作者权限 接口新增云文档权限。」即一次授权要写两套。
- **协作者类型**：`open_id` / `union_id` / `user_id` / `chat_id`（群）/ `department_id` / `open_department_id`（部门）——支持把**群、部门**整体设为协作者。[批量新增协作者](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-role-member/batch_create.md)
- **明确不支持高级权限的场景**：「在线文档和电子表格中嵌入的多维表格、知识库中的多维表格不支持开启高级权限。」[高级权限概述](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/bitable-v1/app-role/advanced-permission-guide.md)
- **仪表盘权限存在文档矛盾**：概述页写「多维表格高级权限接口暂不支持设置仪表盘权限」，但 v1/v2 的「新增自定义角色」请求体都明确带 `block_roles`（`block_perm` 0/1）。结论：以接口字段为准，仪表盘可做「可读/不可读」二元控制，无更细粒度。
- 权限相关 scope：`base:role:read` / `base:role:create` / `bitable:app`；role 接口自定义应用与商店应用均支持。

## 3. 仪表盘（Dashboard）

- **本质是 block**：「仪表盘的唯一标识为 `block_id`，以 `blk` 开头」，可从 URL 或「列出仪表盘」接口获取。[概述·仪表盘 block](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md)
- **API 只有两个**：`GET /open-apis/bitable/v1/apps/:app_token/dashboards`（列出，返回 `block_id`、`name`、分页 `page_token`/`has_more`）与 复制（基于现有仪表盘复制出新的仪表盘）。[列出仪表盘](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-dashboard/list.md) / [复制仪表盘](https://open.feishu.cn/document/server-docs/docs/bitable-v1/app-dashboard/copy.md)
- **没有图表级 API**：`app-dashboard/get` 路径返回 404；即开放平台**不能**通过 API 新建/配置图表组件、不能读图表数据，只能列举与复制整个仪表盘（图表配置只能在 UI 里做）。
- **图表类型（官方原文，未列全）**：「通过**柱状图、条形图、折线图**等多种图表类型直观展示与分析数据」；正文另提到**指标卡**、**排行榜**、**散点图**、以及「使用仪表盘的组合图」「图表联动」「TopN」。[使用多维表格仪表盘](https://www.feishu.cn/hc/zh-CN/articles/161059314076)（帮助中心，正文由页面内嵌富文本解出；组件类型清单在原文中为表格/图片，未取全 → **完整图表清单未获取**）
- **数据源**：官方口径为「从不同的维度对多维表格中的数据进行统计」，即数据源是本多维表格内的数据表/视图；跨表、跨 Base、外部数据源**未获取**（文档未述）。
- **分析能力**：组件级基础配置（数据源与数据范围、图表类型、颜色、类别与统计值、排序）、自定义配置（背景/字体/字号/图例；指标卡、排行榜可设小数位数与数字格式）、分析（图表联动、TopN）。（同上）
- **权限**：通过自定义角色的 `block_roles` 控制可读/不可读（见 2.1）；v2 概述称暂不支持（见 2.2 矛盾说明）。

## 4. 自动化（自动化流程 / 工作流）

### 4.1 官方定义与 API 边界

- 定义：「自动化流程是用户给多维表格设定的自动运行规则。设定“触发条件”和“执行操作”以后，多维表格会根据数据变更，自动执行下一步操作。」流程 ID 为 `workflow_id`。[概述·自动化流程](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md)
- **开放平台只能「列出」和「开关」**：`GET /open-apis/bitable/v1/apps/:app_token/workflows`（返回 `workflow_id`/`status`/`title`）、`PUT .../workflows/:workflow_id` body `{status: Enable|Disable}`。**无创建/编辑流程节点的 API**（未找到该接口）。[列出自动化流程](https://open.feishu.cn/document/docs/bitable-v1/app-workflow/list.md) / [更新自动化流程状态](https://open.feishu.cn/document/docs/bitable-v1/app-workflow/update.md)
- scope：`base:workflow:read`、`base:workflow:write`，或 `bitable:app` / `bitable:app:readonly`。
- **启用权限门槛**：「仅多维表格所有者和对多维表格拥有可管理权限，且与所有者属于同一企业的用户可启用自动化流程。」[使用多维表格自动化流程](https://www.larksuite.com/hc/zh-CN/articles/360048488445)

### 4.2 触发条件（官方一览表，8 类 + 2 个内测）

| 触发条件 | 官方说明要点 |
|---|---|
| 添加新记录时 | 必须至少选一个字段「不为空」以防空记录触发；按钮字段与人员字段扩展出的字段不可选 |
| 修改记录时 | 可选「所有记录/指定记录」并勾选关注字段，可设触发值；**不支持**关注：按钮、自动编号、创建人、创建时间、人员字段扩展字段 |
| 新增/修改的记录满足条件时 | 仅当所设字段**本身发生变更且满足条件**才触发；已有记录满足条件不触发 |
| 到达记录中的时间时 | **一次性触发**，不支持周期；只支持日期字段、创建时间字段、显示格式为日期的公式字段 |
| 定时触发 | 可自定义日期时间与是否重复；设截止日期当天不触发；「每月 31 日」遇小月/2 月则跳过 |
| 点击按钮时 | 覆盖数据表「按钮字段」、仪表盘「按钮组件」、消息卡片底部按钮；仅可阅读权限者也能借此触发 |
| 接收到 webhook 时 | 「外部系统发生变更后，发送 HTTP 请求（POST）至多维表格流程」，实现跨 Base/外部系统联动 |
| 接收到飞书消息时（内测） | 多维表格机器人在群组/单聊收到符合条件消息时触发；可筛关键词、指定发送人、新话题、含图片文件；可引用消息 ID/内容/发送人/时间/群组等 |
| 接收到 Outlook 邮件时（内测） | 关联 Outlook 邮箱收信触发，可用主题/正文关键词、发件/收件/抄送地址作条件 |

来源：[工作流和自动化触发条件与执行操作一览](https://www.feishu.cn/hc/zh-CN/articles/740947703250)、[区分多维表格工作流和多维表格自动化](https://www.feishu.cn/hc/zh-CN/articles/470261575139)（均为帮助中心，正文由页面内嵌富文本解出；原文为多列表格，单元格归属可能有错位，已按语义归并）。

### 4.3 执行操作

- **基础操作类**：发送飞书消息、发送飞书邮件、新增记录、修改记录、查找记录、发送 HTTP 请求、延迟。（同上）
- **飞书应用类**：创建/删除飞书日程、创建/删除飞书任务、创建飞书群组、添加群成员、移除群成员。
- **AI 类**：`AI 更新记录`、`AI 生成文本`（详见第 5 节）。
- **自动化插件**：「通过添加自动化插件，无需额外技术配置，即可快速执行复杂操作。此处可见的插件类型取决于所在企业的管理员启用了哪些多维表格插件」——即**插件能力由企业管理端控制**，文档不枚举。（同上）
- **审批**：官方触发/操作一览中**未出现**「发起审批」类节点 → 与审批的组合方式**未获取**。

### 4.4 自动化 vs 工作流（同一套触发/操作，两套 UI）

| 维度 | 自动化 | 工作流（内测中） |
|---|---|---|
| 适用 | 节点少（2–4 步）、无判断的简单场景 | 多节点、复杂逻辑 |
| 入口 | 右上角「自动化」按钮 → 弹窗 | 左下角，与新建数据表/仪表盘同路径，建成后列在左侧目录 |
| 画布 | 不可缩放，只显示 1–2 个节点详情 | 可缩放/拖拽，画布式，节点可拖拽改顺序、可自定义节点名 |
| 条件分支 if-else / 多分支 | **不支持** | **支持** |
| AI 节点 | 有（AI 更新记录 / AI 生成文本） | 种类更丰富的 AI 节点 + 「节点捷径中心」 |
| 触发条件 | 见 4.2 | 「与自动化相同」 |
| 额度 | **工作流与自动化共用每月自动化流程额度**（工作流会占用自动化的运行次数） | 同左 |

来源：[区分多维表格工作流和多维表格自动化](https://www.feishu.cn/hc/zh-CN/articles/470261575139)。

## 5. AI 能力

### 5.1 AI 字段捷径（表格内 AI 的主入口）

- 「多维表格字段捷径将高频场景所需的计算和生成能力封装进字段中……**字段捷径分为 AI 类和公式类**，本文介绍 AI 类。使用 AI 字段捷径可以借助 AI 能力进行**文本处理、图像处理、音视频处理**等。」[使用多维表格 AI 字段捷径](https://www.feishu.cn/hc/zh-CN/articles/464880997049)
- 官方成熟的标注：「AI 应用成熟度：**M3（生产就绪期）**」（同上）。
- 已列出的 AI 文本类捷径：**分类、翻译、智能标签、信息提取、总结、AI 自定义填充**（自定义 AI 自动填充）。（同上，第 5 节被自动化文档交叉确认）
- **额度机制**：「AI 字段捷径每月均有一定的免费使用额度。超出免费额度后，由飞书科技和火山引擎提供的字段捷径可以继续使用**企业购买的 AI 额度**或**个人会员的额度**。」（同上）
- 入口：字段面板 → 悬停「探索字段捷径」→「字段捷径中心」→ 选用并配置。（同上）

### 5.2 自动化里的 AI 动作

- **AI 更新记录**：「自动更新一个数据表中 AI 字段的内容。可同时选择多个 AI 字段进行更新。仅适用于所选数据表中有 AI 字段、且前置步骤中有具体指定记录的情况。**注：此处仅支持对飞书提供的 AI 字段捷径进行更新**，即 分类、智能标签、翻译、自定义 AI 自动填充、总结、信息提取。不支持自动化更新其他字段。」
- **AI 生成文本**：「配置指令，由 AI 生成文本内容。支持引用多维表格中的内容，或是引用前置自动化步骤产生的数据，进行润色、总结并生成一段文本。生成的文本内容还可以进一步作为后续的自动化步骤的输入。」

来源：[工作流和自动化触发条件与执行操作一览](https://www.feishu.cn/hc/zh-CN/articles/740947703250)。

### 5.3 字段捷径中的「多维表格智能体」（内测）

- 「字段捷径中新增多维表格智能体。你可以在字段中配置需要智能体执行的自动化任务，包括任务的**触发条件、执行任务的智能体、任务内容、任务结果的输出形式**等。启用自动更新后，当指定字段发生变更时，系统会自动调用智能体重新执行任务。」
- 状态与端：「内测信息：功能内测中。」「设备要求：支持在**飞书桌面端、网页版**操作。」

来源：[在字段捷径中使用多维表格智能体](https://www.feishu.cn/hc/zh-CN/articles/182197102682)。

### 5.4 开放平台侧的 AI 缺口

- open.feishu.cn 的 bitable-v1 接口清单（app/table/view/record/field/dashboard/role/member/workflow）中**没有** AI 字段、AI 捷径、智能体的专用接口；`aily`（智能伙伴创建平台）文档路径 `server-docs/docs/aily-v1/aily-overview.md` 返回 404。→ **AI 能力的 API 化程度：未获取**（未见公开接口文档）。

## 6. 协作与集成

### 6.1 四种形态（官方表格）

| 形态 | 资源定义 | URL 前缀 | app_token 获取方式 |
|---|---|---|---|
| 文件夹中的多维表格 | Base app | `feishu.cn/base` | URL 中直接取 |
| 知识库下的多维表格 | Base app + wiki node | `feishu.cn/wiki` | 调 wiki `get_node`，`obj_type=bitable` 时取 `obj_token` |
| 文档嵌入多维表格 | Base docx block | `feishu.cn/docx` | 调 docx「获取文档所有块」，`block_type=18`，`bitable.token` = `app_token + "_" + table_id` |
| 电子表格嵌入多维表格 | Base sheet block | `feishu.cn/sheets` | 调 sheets「获取表格元数据」，`blockInfo.blockType=BITABLE_BLOCK` 时 `blockToken` 同上格式 |

来源：[多维表格概述·多维表格形态](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md)。注意：文档/表格内嵌、知识库内的 Base **不支持开启高级权限**；嵌入到文档的 Base 也拿不到 `view_id`（同页）。

### 6.2 多端

- 仪表盘：「项目数据实时把控：项目关键数据在**移动端**即可实时查看」[使用多维表格仪表盘](https://www.feishu.cn/hc/zh-CN/articles/161059314076)。
- 智能体字段捷径：仅「飞书桌面端、网页版」[在字段捷径中使用多维表格智能体](https://www.feishu.cn/hc/zh-CN/articles/182197102682)。
- 移动 App（iOS/Android）与小程序对多维表格的完整支持矩阵：**未获取**（官方文档未给出端能力对照表）。

### 6.3 与飞书其它产品组合

- **文档 / 电子表格**：作为 block 嵌入（见 6.1），但嵌入式 Base 有权限与 `view_id` 限制。
- **知识库**：作为 wiki node 挂载，`app_token` 需经 wiki 接口换取。
- **群 / 消息**：自动化可「创建飞书群组、添加/移除群成员」，可「发送飞书消息」；可反向以「接收到飞书消息时」（多维表格机器人，内测）作为触发条件。
- **日程 / 任务**：自动化可创建/删除飞书日程、创建/删除飞书任务。
- **邮件**：可发送飞书邮件；可监听 Outlook 邮件（内测）。
- **审批**：未见官方节点 → **未获取**。

### 6.4 OpenAPI / 事件 / Webhook

- **OpenAPI 资源族**：app、table、view、record、field、dashboard（list/copy）、role、member、workflow（list/update）。统一前缀 `https://open.feishu.cn/open-apis/bitable/v1/`（角色新版为 `open-apis/base/v2/`）。鉴权：`tenant_access_token` 或 `user_access_token`（Bearer）。[概述·方法列表](https://open.feishu.cn/document/server-docs/docs/bitable-v1/bitable-overview.md)
- **记录变更事件**：事件类型 `drive.file.bitable_record_changed_v1`。前提：先调「订阅云文档事件」（drive-v1/file/subscribe）。三个重要限制：① 公式字段值变化**不触发**；② 事件体中**不含**公式字段的值；③ 字段变更时会**同时**触发「文件编辑」事件。应用身份订阅时需同时具备应用身份与用户身份的 `bitable:app` 或 `drive:drive` 权限。[多维表格记录变更](https://open.feishu.cn/document/docs/bitable-v1/events/bitable_record_changed.md)
- **入站 Webhook（另一种集成路径）**：自动化/工作流的触发条件「接收到 webhook 时」——外部系统直接 POST 到该流程，即可驱动表内动作；与之配对的是执行操作「发送 HTTP 请求」（出站）。这两者构成**双向 HTTP 集成**，无需写后端代码。（来源见 4.2 / 4.3）
- 未获取：多维表格是否有官方「出站 webhook 订阅」（即由 Base 主动回调外部 URL）的独立产品化能力——现有文档只体现自动化动作「发送 HTTP 请求」与事件订阅两条路径。

## 7. 未获取 / 存疑清单（勿引用为结论）

1. **记录数上限的绝对数字**：官方只说「不同租户不同，开放平台无额外限制」，需在 UI 内查看（原文附截图，无法读取数值）。
2. **仪表盘完整图表类型清单**：帮助中心该节为表格/图片，只解出「柱状图、条形图、折线图、指标卡、排行榜、散点图」。
3. **app-block（插件/小组件/区块）接口**：`bitable-v1/app-block/{list,create}.md`、`block/list.md` 全部 404 → 未获取。仅知「多维表格插件」作为自动化执行操作存在，且企业管理员控制可见插件范围。
4. **自动化流程的创建/编辑 API**：仅 list 与 update(status)，未见 create/节点编辑。
5. **AI 能力的 API**：无 AI 字段/捷径/智能体接口文档；`aily-v1` 文档 404。
6. **与审批的组合**：官方触发/操作一览未列审批节点。
7. **移动端/小程序完整支持矩阵**：未获取。
8. **仪表盘权限的矛盾**：概述称接口暂不支持仪表盘权限，但请求体含 `block_roles`（见 2.2）。

---

### 附：本次实际抓取成功的 URL

- open.feishu.cn：`bitable-overview`、`app-table-view/create`、`app-table-field/list`、`app-table-field/guide`、`app/create`、`app/get`、`app/update`、`app-dashboard/list`、`app-dashboard/copy`、`app-role/{list,create,advanced-permission-guide}`、`app-role-member/{list,create,batch_create}`、`advanced-permission/base-v2/app-role/{list,create}`、`app-workflow/{list,update}`、`events/bitable_record_changed`（均取 `.md` 正文）。
- www.feishu.cn / www.larksuite.com 帮助中心（内嵌富文本解出正文）：`464880997049` AI 字段捷径、`182197102682` 字段捷径中的智能体、`470261575139` 工作流 vs 自动化、`740947703250` 触发条件与执行操作一览、`161059314076` 仪表盘、`697278684206` 快速上手、`360048488445`（larksuite）使用自动化流程。
