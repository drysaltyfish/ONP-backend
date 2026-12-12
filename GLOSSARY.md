# ONP 后端

ONP（网协维枢 / Online N-Dimensional Platform）是一个可自托管的协作型多维数据平台，核心产品形态是维枢表格，后端以 Go 与 PostgreSQL 实现。

## Language

**维枢表格（Weishu Table）**：
本产品对外呈现的多维表形态，由应用、数据表、字段、记录与视图组成的结构化数据协作单元。
_Avoid_: 多维表格、Base、Bitable

**应用（App）**：
承载一组数据表、视图、仪表盘、工作流与页面的顶层容器，也是权限与配额的归属单位。
_Avoid_: 工作区、空间、文件

**数据表（Table）**：
应用内一组同构记录的集合，其结构由字段定义决定。
_Avoid_: 工作表、Sheet

**字段（Field）**：
数据表中的一列，具有固定的类型与校验规则。
_Avoid_: 列、属性、Column

**记录（Record）**：
数据表中的一行，由该表各字段的取值组成。
_Avoid_: 行、条目、Row

**单元格（Cell）**：
一条记录在一个字段上的取值，是并发写入的最小单位。
_Avoid_: 格子、值

**单元格线上形态（Cell Wire Form）**：
一个单元格离开服务时的形态：CSV/xlsx 的单元格文本、JSON 的成员值。存储形态（`records.data`）
到线上形态的转换只在 `internal/cellform` 里定义，两个方向互为逆，因此导出的文件可以原样导回。
_Avoid_: 导出格式、序列化格式

**视图（View）**：
同一数据表数据的一种呈现定义，包含筛选、排序、分组与字段显隐等配置，本身不复制数据。
_Avoid_: 报表、快照、子表

**仪表盘（Dashboard）**：
由一个或多个图表组件组成的聚合分析单元，数据取自数据表。
_Avoid_: 报表、BI、看板

**工作流（Workflow）**：
由触发条件与若干动作节点组成的自动化流程。
_Avoid_: 自动化流程、机器人、Bot

**页面（Page）**：
应用中面向使用者的界面单元，由组件与页面级权限规则组成。
_Avoid_: 应用模式、小程序、前端

**租户（Tenant）**：
一个独立的数据与权限边界，对应一家使用本系统的组织。
_Avoid_: 企业、组织、workspace

**主体（Principal）**：
可被授予权限的对象，取值为用户或用户组。
代码标识：policy 层用 Subject 表示同一概念（策略判定的主体），identity 层用 user/group。
_Avoid_: 协作者、成员、账号

**角色绑定（Role Binding）**：
「某主体在某资源上拥有某角色」的一条授权记录。
_Avoid_: 权限、ACL、授权表

**协同操作（Operation）**：
一次对单元格的写入意图，携带其写入时所基于的记录版本。
_Avoid_: 事件、delta、patch

**里程碑（Milestone）**：
按能力纵深划分的交付批次，每批交付一个可演示的端到端闭环。
_Avoid_: 阶段、Sprint、迭代

**管理面（Admin Surface）**：
面向平台与租户管理者的接口集合，与业务接口同服务不同作用域。
_Avoid_: 后台、运维系统、管理后台 UI

**配置热更新（Hot Config）**：
写入后无需重启进程即可生效的配置变更方式，密钥与连接串不在其内。
_Avoid_: 动态配置、热加载文件

**功能开关（Feature Flag）**：
按租户开启或关闭某项能力的配置项，关闭时对应接口不可用。
_Avoid_: 灰度、白名单、权限

**主字段（Primary Field）**：
数据表的索引列，建表时自动创建，决定记录在表格中的标识与默认展示；不可删除、不可移动。
_Avoid_: 首列、标题列、索引字段

**字段类型声明（Field Type Registration）**：
一种字段类型的完整声明：显示名、值形态、属性校验、取值归一化、可与哪些类型互转、能否作主字段/唯一/必填，以及它如何被索引。注册表由组合根构造一次后不可变，读写两条路径都从同一份声明取值。
代码标识：`fieldtype.Registration`、`fieldtype.Registry`（`fieldtype.New(...)`）；关系类型由 `link.Registrations()` 追加。
_Avoid_: 类型表、注册全局、Register 方法

**索引策略（Index Spec）**：
字段类型声明里「这一列怎么建表达式索引」的那一项：索引用哪种形态（文本 btree / numeric btree / 日期 btree / GIN，或完全不建），以及是否额外建分组索引。数据层只负责把策略渲染成 DDL，不再按类型写分支。
代码标识：`fieldtype.IndexSpec`（`Index.Kind` + `Index.Grouped`），渲染点 `data.fieldIndexDDL`。
_Avoid_: 索引类型 switch、硬编码索引

**表序号（Table Sequence）**：
单张数据表内单调递增、无空洞的协同序号，用于广播排序与断线补齐。
代码标识：数据表字段 seq（tables.seq），协同侧由 hub 推进。
_Avoid_: 全局序号、操作 ID

**授权纪元（Authorization Epoch）**：
租户内的授权缓存版本；角色、绑定或组变更时递增，使各实例立即失效旧判定。
代码标识：identity.AuthEpoch（使会话与令牌失效）与 policy 判定缓存的 epoch（使判定失效）是同一概念的两处落点。
_Avoid_: 缓存版本、权限版本

**保留窗口（Retention Window）**：
协同操作可被增量补齐的时间或条数范围；超出后只能降级为快照。
_Avoid_: 缓存窗口、历史窗口

**悬空引用（Dangling Link）**：
单向关联字段指向的目标记录或目标表已被删除，引用方保留但摘要不可用。
_Avoid_: 失效外键、孤立记录

**任务（Job）**：
一次异步执行的记录，携带类型、状态、进度与结果；导入、导出、表级恢复、搜索重建与审计异步导出都是它的一个类型。
代码标识：jobs.Job（status 为 pending/running/succeeded/failed/cancelled/expired）。
_Avoid_: 作业、后台进程、Job 队列、异步请求

**产物（Artifact）**：
任务产生、可下载的输出文件（干跑报告、导出文件、审计导出），7 天内可按 ID 下载，过期返回 410。
代码标识：jobs.Artifact，落盘在 ARTIFACT_DIR/<tenant>/<job>/<artifact>。
_Avoid_: 附件、临时文件、导出结果、下载链接

**租约（Lease）**：
worker 认领任务时写下的所有权窗口（worker_id 与 lease_until）。续约、进度与终态写入都以它为准：
租约过期即视为可能已被回收，旧 attempt 不再写任何东西；维护扫描只回收「已过期」的租约。
代码标识：jobs.Lease（Renew / Owned / Progress / Release / Artifacts）。
_Avoid_: 锁、心跳锁、任务进程

**任务执行（Run）**：
一次 attempt 的进程内句柄，携带任务行、执行身份（租户/操作者/request_id）、租约与产物存储；
handler 只通过它工作，不再自己从任务行重建身份。
代码标识：jobs.Run（Context / Lease / Artifact / Progress / KeepStaging）。
_Avoid_: 作业上下文、后台 ctx

**关系边（Relation Edge）**：
「某条记录的某个关联字段指向某条目标记录」的一条持久化事实，是关系数据的唯一事实源；`records.data` 里的关联值是它的派生快照。
代码标识：record_links（详见 [ADR-0011](docs/adr/0011-record-links-source-of-truth.md)）。
_Avoid_: 外键、链接表、link 值

**双向关联（Duplex Link）**：
两侧互为镜像的关联字段：在一侧建立指向对端表的字段时，对端表自动出现反向字段，删除任一字段联动删除对端。
代码标识：fieldtype.DuplexLink，镜像关系记在 property.symmetry_of。
_Avoid_: 双向链接、反向关系、多对多字段

**查找引用（Lookup）**：
经本表的一个关联字段**单跳**读取对端记录某个字段的值，只读、不落库；可筛选，不可排序、不可聚合。
代码标识：fieldtype.Lookup，属性为 link_field_id 与 target_field_id。
_Avoid_: 关联查找、跨表字段、公式列、rollup

**分词模型（Search Model）**：
把文本切成词条的那套「分词器版本 + 业务词典哈希 + 连接/过滤规则版本」；索引与查询必须处于同一分词模型，不一致时搜索返回 409 并触发重建。
代码标识：configs 的 search.model 键，取值为 `gse/<版本>+dict/<词典哈希>+rules/<规则版本>`。
_Avoid_: 索引版本、分析器、词表

**视图主体（View Subject）**：
被授予某个受限视图可见性的对象，取值为用户或用户组；restricted 视图至少有一个主体。
代码标识：view_subjects(subject_type, subject_id)。
_Avoid_: 白名单成员、共享对象、协作者

**评论（Comment）**：
记录或单元格上的一条讨论，可带一层线程回复与解决标记；评论是讨论而不是数据写入——不改变记录 `version`、
不写 `operations`、不推进表 `seq`。
代码标识：`comments` 表与 `internal/comments` 包；动作族 `comment:create`（发表/回复）与 `comment:manage`
（改删任意评论、解决任意线程）。
_Avoid_: 留言、备注、annotation

**通知（Notification）**：
投递给某个主体的站内消息，来源是评论里的 @提及；只投递给对目标记录有读权限的主体。本人收件箱用
`GET /v1/notifications` 读取（offset 分页，`unread_only` 时 `total` 即未读数），`POST /v1/notifications:read`
幂等标记已读；订阅与 Webhook 仍属 M4（F-CLB-006）。
代码标识：`notifications` 表与 `internal/notifications` 包。
_Avoid_: 消息、推送、提醒

**提及（Mention）**：
评论正文里对用户或用户组的结构化引用（请求体 `mentions[]`）；组按成员展开、逐人判权，额度按**解析成本**
计（给出的 ID 数 + 群组展开出的成员数），上限是 `limit.mentions_per_comment`（默认 50），超限 422
`limit.mention_count_exceeded` 且被拒请求不落任何行。
代码标识：`mentions` 表与 `internal/comments/mentions.go`。
_Avoid_: @、引用、tag

**表单（Form）**：
视图的一种呈现类型：把记录字段排成可填写的表单项并控制可见与必填；配置是视图配置的一个区段，公开提交
端点属 M3。
代码标识：`views.FormConfig`、`views` 包 `config.go` 里的 `"form"` 视图类型。
_Avoid_: 问卷、填报表、收集表

**共享令牌（Share Token）**：
绑定到一个 `restricted` 视图的短期访问凭证：只存哈希、明文仅在创建响应出现一次、可撤销，且仍然需要登录
——令牌只解锁视图，不放宽记录与字段权限。
代码标识：`view_share_tokens` 表与 `views.DefaultShareTokenTTL`（30 天）。
_Avoid_: 分享链接、公开链接、越权凭证

**在线状态（Presence）**：
协同通道里广播的瞬时成员状态（在线成员、正在编辑的单元格、光标位置）；不落库、不进入审计，高频变化按
节流合并而非逐条转发。
代码标识：`collab.FramePresence`（帧类型 `presence`）。
_Avoid_: 心跳、在线列表、光标同步

**抑制广播（Suppressed Broadcast）**：
一次批量写入（导入、表级恢复）把逐条操作的广播状态置为抑制：操作照常落库并为历史与审计所见，但不逐条
广播，提交后只发一条摘要帧（如 `table_changed{reason:"restore"}`），客户端据此整体刷新。
代码标识：`records.BroadcastSuppressed`（落库为 `operations.broadcast_status`）。
_Avoid_: 静默写入、不广播、批量跳过

**可写性（Writability）**：
读响应里对「这个主体能不能改这一行、能改哪些字段」的回答：`can_write` 是行级（持有 `record:update` 且该行
当前值命中合并行谓词），`fields_writable` 是字段级（可写字段 ID，升序，已排除服务端维护字段）。两者都按当前
值算出、总是下发，且不预告「改谓词引用字段后出界」的拒绝；不做服务端缓存。
代码标识：`records.Writability`、`records.Record.CanWrite`、`records.Record.FieldsWritable`、ADR-0017。
_Avoid_: 可编辑、只读标记、试写、预检写

**行谓词语义（Row Predicate Semantics）**：
一条存储的行谓词在「字段类型 × 算子 × 比较值」上「是否接受、如何判定、比较值如何规范化」的唯一答案。读路径把它编译成 SQL、写路径在进程内求值，两边是同一张语义表的两个 adapter，新增算子只改语义表与字段类型声明；谓词无法求值时两条路径都按「无行命中」处理，绝不放宽。零值表示「不设限」而不是「全放行」，消费点用 `Restricts()` 显式区分。
代码标识：`records.RowPredicate`、`records.Resolve`、`records.NormalizeOperand`、`records.MatchCell`（进程内 adapter）、`query.compileLeaf`（SQL adapter）、`query.GroupableType`（分组白名单唯一来源）。
_Avoid_: 过滤器实现两份、进程内谓词副本、全放行零值

