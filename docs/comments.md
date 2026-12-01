# 记录与单元格评论（M2-07）与提及通知（M2-13）

本文说明 `internal/comments` 与 `internal/notifications` 的接口、权限、状态与已知取舍，
对应工单 `.scratch/m2-presentation/issues/07-comments.md`、`13-mentions-notifications.md`
与 `spec.md` §D3.1/D3.2/D3.3/D3.7。

评论是**讨论**而不是数据写入：它不改变记录 `version`、不写 `operations`、不推进
`tables.seq`，因此一次讨论不会让客户端重同步数据。

## 端点

| 方法 | 路径 | 权限 | 说明 |
|---|---|---|---|
| GET | `/v1/records/{record_id}/comments` | 记录可读 | offset 分页，`{items,total}`，线程顺序 |
| POST | `/v1/records/{record_id}/comments` | 记录可读 + `table:comment:create` | 201，发表评论或回复 |
| PATCH | `/v1/comments/{comment_id}` | 作者或 `table:comment:manage` | 200，正文与 `resolved` |
| DELETE | `/v1/comments/{comment_id}` | 作者或 `table:comment:manage` | 204，软删除 |

路径里只有记录 ID：评论所属的表与应用由记录反查，调用方不必知道 `table_id`。

## 权限矩阵

评论动作挂在**表**资源上（不是独立的资源族）：评论属于某张表的某条记录，能评论的授权
就是那张表的授权。

| 动作 | 系统角色 | 说明 |
|---|---|---|
| `table:comment:create` | 所有者 / 管理员 / 编辑者 / 阅读者 | 发表评论与回复 |
| `table:comment:manage` | 所有者 / 管理员 / 编辑者 | 改删任意评论、解决任意线程 |

`table:manage` 蕴含全部表动作，因此所有者与管理员自动拥有两者；编辑者显式声明两者；
阅读者只有 `comment:create`，可以讨论但不能改删他人的评论。自定义角色需显式声明，
未声明即无权。

单条评论的改删还要过「作者本人或 `comment:manage`」这一关：`comment:create` 不包含
改删他人评论的能力。

## 可见性

评论接口复用记录读接缝 `records.GetRecord`，因此权限与行谓词只有一处判定：

- 表级读权限缺失 → 403 `perm.denied`（与记录读一致）；
- 记录落在调用者行谓词之外或已软删 → 404 `resource.not_found`（不泄露存在性）；
- 记录可见但评论已删/不存在/跨租户 → 404 `comment.not_found`。

改删时记录不可见一律回 `comment.not_found`，而不是 403：否则一个已失去行可见性的作者
能通过错误码差异确认评论仍然存在。

## 数据模型

迁移 `0015_comments.sql`。

| 列 | 说明 |
|---|---|
| `id` / `tenant_id` / `app_id` / `table_id` / `record_id` | ULID 文本；表删除级联，记录删除不级联（评论随记录软删保留） |
| `field_id` | 可空；单元格评论指向该表的活跃字段，否则 422 |
| `parent_id` | 可空；回复直接回应的那条评论 |
| `root_id` | 可空；线程根。顶级评论两者皆空 |
| `author_id` | 发表者 |
| `body` | 1–10,000 字符（按 rune 计），首尾空白不裁剪 |
| `mentions` | `jsonb` 数组，去空去重；结构化解析结果另存 `mentions` 表（见下节） |
| `resolved_at` / `resolved_by` | 解决标记与解决人，成对出现 |
| `deleted_at` | 软删除时间 |

索引：`(record_id, created_at DESC) WHERE deleted_at IS NULL`、`(table_id, created_at DESC)`、
`(root_id)`。

## 线程语义

线程只有一层：

- 顶级评论：`parent_id` 与 `root_id` 皆空；
- 回复顶级评论：`parent_id = root_id = 根评论`；
- 回复一条回复：`root_id` 仍是线程根，`parent_id` 是它回应的那条回复——线程不因此
  长出第二层，列表里仍是同一串。

父评论必须是同一记录上的活跃评论：跨记录 422（`parent_id` 定位），不存在/已删 422。

## 上限

单条记录的活跃评论上限 **1,000**（`comments.MaxPerRecord`）。第 1,001 条返回
409 `limit.comment_count_exceeded`，`details.current` 是这次请求会产生的计数（1,001），
`details.limit` 是上限。计数与插入在记录行锁内完成，两个并发发表不会同时越过上限；
被拒的请求既不留评论行也不留审计行。

单条评论的提及额度 **50**（`limit.mentions_per_comment`，可按租户覆盖）。额度按**解析
成本**计数，而不是按 `mentions[]` 的长度：`mentions[]` 里每个 ID 占一个额度，群组再把
它展开出的每个成员各占一个额度（一个群组 ID + 30 名成员 = 31 个额度）。超过额度返回
422 `limit.mention_count_exceeded`，`details.current` 是计数到超限为止的额度（已给的
ID 数，或 ID 数加上已展开的成员数），`details.limit` 是上限。判定在写入事务之前完成：
被拒的请求不留评论行、提及行、通知行与审计行，也不会为超限的 ID 做身份读或记录读。

## 提及与通知（M2-13）

评论正文里的 @ 是**文本**，`mentions[]` 是它的**结构化形式**：只接受用户 ID 与组 ID。
发表评论时逐主体判定「该主体对记录是否有读权限」——复用记录读接缝
`records.GetRecord`，因此权限、行谓词和可见性与记录读完全一致，评论端点不发明第二套规则。

- 有权限 → 写一条 `mentions`（`notified=true`）+ 一条 `notifications`（kind=`mention`）；
- 无权限 → `mentions.notified=false`，不产生通知，正文不变；
- 组按成员展开逐人判定：成员各自判权，只通知有权限者；组本身一条 mention 行，
  当且仅当至少一名成员被通知时 `notified=true`；
- 作者提及自己不产生通知（`notified=false`）；
- 主体不存在、跨租户、已禁用 → 不写 mention 行、不通知、也不报错，正文与 `mentions[]`
  原样保留，避免评论端点变成账号存在性探针；
- 提及额度（见「上限」）在解析之前判定，超限是**整条评论**的 422：不做部分投递，
  也不会因为多出来的 ID 恰好不存在而放行。

`mentions` 与 `notifications` 都在评论事务内写入：评论、提及、通知一起提交或一起回滚。
迁移见 `0017_notifications.sql`。

## 通知收件箱（M2 最小面）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/v1/notifications` | 只返回调用者本人的通知，`{items,total}`，offset 分页；`unread_only=true` 过滤未读，其 `total` 即未读数 |
| POST | `/v1/notifications:read` | body `{ids[]}` → 204；幂等（已读行保留首次 `read_at`，不写第二条审计）；单次最多 `limit.batch_size` 个 ID，超限 422 `limit.batch_size_exceeded` 且一条都不翻 |

通知只对本人可见：他人的、跨租户的与不存在的 id 一律 404 `resource.not_found`，
不会泄露通知是否存在。评论软删不删除通知（历史可查），列表用 `resource_deleted=true`
标注目标已删除。订阅、Webhook 与汇总属 M4（F-CLB-006），本里程碑不翻。

## 审计

`comment.create` / `comment.update` / `comment.delete` 在业务事务内写入（失败一起回滚），
已注册进 `audit.DefaultRegistry`。摘要只保留标识与变更标记（`table_id`、`record_id`、
`parent_id`、`field_id`、`resolved`、`body_changed`）：正文属于讨论内容，审计行不复制它。
软删除保留行，因此审计条目始终能指回被删除的评论。

提及与收件箱另有两个 action：`comment.mention`（每个主体一条，`notified` 记录是否通知，
因此「无读权限」本身也是可审计事实）与 `notification.read`（**一次调用一条**，摘要里是
这一批翻成已读的条数 `count`：审计的事实是「这个调用者读了这一批」，逐条落行会让最高频
的低价值写成为审计表最大的生产者；只在实际翻动过未读时写，重复标记不产生第二条）。

## 错误码

| 码 | HTTP | 场景 |
|---|---|---|
| `comment.not_found` | 404 | 评论不存在、已删、跨租户，或所属记录对调用者不可见 |
| `limit.batch_size_exceeded` | 422 | 一次已读请求的 `ids` 超过 `limit.batch_size` |
| `limit.comment_count_exceeded` | 409 | 单记录活跃评论超过 1,000 |
| `limit.mention_count_exceeded` | 422 | 单条评论的提及额度（含群组成员展开）超过 `limit.mentions_per_comment` |
| `perm.denied` | 403 | 缺 `comment:create`，或非作者且无 `comment:manage` |
| `resource.not_found` | 404 | 记录不存在、已删、跨租户，或落在行谓词之外 |
| `validation.invalid` | 422 | 正文为空/超长、`field_id` 不是活跃字段、`parent_id` 非法 |
| `pagination.cursor_unsupported` | 422 | 列表只支持 offset 分页 |

## 已知取舍

- **提及只在发表时判定**：之后被提及者失去读权限不会回收已发出的通知；按提及反查
  记录也不提供。
- **仅 `mention` 一种通知**：M2 只写提及通知，订阅、Webhook、汇总属 M4（F-CLB-006）。
- **列表按 `created_at, id` 升序**：线程根先于回复，便于前端直接渲染；倒序需要另开参数，
  当前不做。
- **评论未读/线程折叠不做**：`resolved_at` 只表示解决标记；通知未读在收件箱里，
  评论级的未读与订阅属 M4。
- **已读上限复用 `limit.batch_size`**：收件箱不另立一个批量键，租户改批量上限时两个
  入口一起收敛；代价是一次已读最多 1,000 个 ID，超过就只能分多次调用。
- **提及额度按成本而不是按条数**：一个群组 ID 可能代表上百名成员，所以额度按「ID 数 +
  展开成员数」计；这也是为什么它不沿用 `limit.batch_size`（1,000 对一次提及的解析成本
  来说太高）。
