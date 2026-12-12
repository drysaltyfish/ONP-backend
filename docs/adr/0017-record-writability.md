# 可写性随记录读响应下发（`can_write` / `fields_writable`）

状态：已采纳（record-writability-01）

## 上下文

前端在渲染「这个格子能不能编辑」时，服务端只在**写入被拒之后**才告知原因：
行谓词外是 403 `perm.row_forbidden`、字段不可写是 403 `field.forbidden`、连动作都没有是 403 `perm.denied`
（[records.md](../records.md)、[FEATURES.md](../../FEATURES.md) §10 F-REC-002、§11 F-PRM-004/005）。
读接口只下发「可读」信息（不可读字段省略并标 `fields_omitted`），于是前端无法在编辑前区分
**可写 / 行只读 / 字段只读 / 无权限**四种状态，只能乐观编辑、撞 403 后整表降级（前端 ADR-0010）。

候选形态有两条：

- **A**：`Record` 增加 `can_write: boolean` 与 `fields_writable: string[]`，在读路径逐行/逐字段下发；
- **B**：新增 `GET /tables/{id}/capabilities` 能力端点，只给动作与字段摘要。

一条硬限制决定了取舍：行级判定依赖**行数据**（行谓词读单元格值，[predicate.go](../../internal/records/predicate.go) 的进程内解释器、
`internal/query` 的 SQL 编译器都如此），所以 B 单独给不出行级 `can_write`；要覆盖行级，B 必须再配一个按值试算的调用，
那正是产品已否掉的「试写/预检写」。

## 决定

### 1. 采用 A：可写性内联进记录读响应

`Record` 增加两个**只增不改**的属性：

```json
{"can_write": true, "fields_writable": ["<field_id>", "..."]}
```

- `can_write` 是行级判定，按记录的**当前值**算；总是下发布尔（不用 `omitempty`），`false` 与「未计算」不再混淆。
- `fields_writable` 是字段级判定，按字段 ID 升序，总是数组（空数组而不是 `null`）。
- 「总是下发」是实现保证：`records.render` 与 `query` 的投影是两个盖章点。`openapi.yaml` 按本票要求只增
  `properties`、不收紧 `required`，所以 schema 不强制这两个键，旧客户端忽略它们即可工作。

### 2. 判定口径只有一处：与写路径同源

```text
can_write       = 主体持有 record:update 且 当前行命中合并后的行谓词
fields_writable = Description.WritableFields − 服务端维护字段（records.serverMaintainedField）
```

- 行谓词用写路径同一个解释器（`matchesPredicate`）与同一份合并谓词（`Description.RowPredicate`），不新增第二个 engine。
- 「持有 `record:update`」是必须显式检查的一步：`Description.WritableFields` 由 `record:create` **或** `record:update` 推导
  （[evaluate.go](../../internal/policy/evaluate.go) `fieldBaseGranted`），只看字段集合会把「能建不能改」的主体报成可写。
- 字段集合再剔除服务端维护字段，用的是 [validate.go](../../internal/records/validate.go) 的 `serverMaintainedField`：
  归一化器、单单元格写入、恢复与读侧共用它，所以「声称可写」与「422 field.readonly」不可能对同一字段同时成立。
- `fields_writable` 与 `can_write` 是两根独立的轴：能建不能改的主体（有 `record:create`、没有 `record:update`）
  会看到非空集合而 `can_write=false`；前端按 `can_write && 集合包含该字段` 判定单元格可编辑。
- 所有序列化 `Record` 的位置都填：写入/批量的 `render`、单条读、列表/`:query`/视图取数/协同快照的 `project`，
  以及复用同一投影的全表搜索。搜索不在本票的验收范围（票面「不做」清单），但它返回同一个 `Record`，
  不填就是让 `can_write:false` 说谎；这是一处**显式签收的范围扩大**，只多一次已经在跑的谓词求值，没有新端点。

### 3. 不下发谓词本体，也不缓存可写性

- 响应只给布尔与字段 ID，不给谓词或其可解析形态，探测面与 `docs/queries.md`「不区分不存在与不可读」的取向一致。
- 行级 `can_write` 依赖（主体授权、该行数据、字段定义），其中行数据随每次写入变化，**禁止按 (表, 主体) 缓存**；
  字段级只依赖（主体、字段定义），但本票不做服务端缓存——`Description` 本身已按授权纪元缓存（[ADR-0003](0003-authz-epoch-cache.md)），
  再叠一层只会多一个失效点。响应无 `ETag`/`Cache-Control`，客户端也不得假设可缓存。

### 4. 验收口径修正：可见的行必然「行可写」

票面验收第 6 条要求「列表 `can_write=false` 的行，`batchUpdate` 返回 `perm.row_forbidden`」。这条断言在现有语义下**不可满足**，
证明如下：读与写由同一次 `Describe` 得到同一份合并谓词，列表在 SQL 里用它过滤，写入在进程内用同一份谓词判定；
因此「出现在列表里」蕴含「当前值命中谓词」。可见行的 `can_write=false` 只可能来自两处：

1. 主体没有 `record:update`——此时写入的失败点是动作级 403 `perm.denied`，根本走不到行谓词；
2. 行的当前值命中谓词、但**改动后的合并值**出界——这是写入时按合并值判定的结果，读接口无从预告。

所以本票把第 6 条落成可满足、且同样验证「三处不漂移」的形式：**同一主体、同一份输入**下，
列表可见性、`records:batchUpdate` 与导入干跑对同一条行谓词给同一个答案（`can_write=true` 的输入两边成功、
出界输入两边都是 `perm.row_forbidden`），并把「可见但不可写」的唯一来源写成用例（缺 `record:update` ⇒ `perm.denied`）。
这是对票面验收的**收窄**，不是放宽：`can_write` 仍然不承诺「改谓词字段前就能预告 403」（票面「不做」最后一条）。

同一条推理也适用于票面验收第 5 条的 I1：它写的是「`can_write=false` 且 PATCH 不改谓词引用字段 → 403
（`perm.row_forbidden` 或 `field.forbidden`）」。而 `can_write=false` 的可达来源只有「缺 `record:update`」，
写入的第一道拒绝就是动作级 403 `perm.denied`，行谓词与字段权限都不会被问到。用例因此断言「被授权拒绝」并
钉住具体码 `perm.denied`（行谓词/字段权限的方向由 I2、I3 与 `TestFieldWritabilityMatchesFieldForbidden` 覆盖）。

## Consequences

- 前端四态可分：`can_write && len(fields_writable)>0` 可写、`!can_write` 行只读、`can_write` 但字段不在集合里 字段只读、
  读接口 403/404 无权限；置灰与撤销栈不再依赖一次注定失败的写请求。
- 契约面：`openapi.yaml` 的 `Record` 只加两个 properties，不改 `required`、不收紧 enum；旧客户端忽略未知键即可。
- 代价：最热的 DTO 多两个键；单页上限 1,000 行、谓词深度 ≤ 5，判定是进程内求值，单页 O(行数 × 谓词节点)，无额外 SQL 往返。
- 不做的部分保持不做：不改 403/404 判定点与错误码、不改谓词合并语义、不加迁移、不做预检写端点、
  不下发谓词本体、不覆盖聚合/历史/导出（它们不返回 `Record`，搜索因共用投影而顺带覆盖）。

## 备选与否决理由

1. **B 单独（能力端点）**：行谓词依赖行数据，B 给不出行级结论；前端仍需一次注定失败的写来区分行只读，回到原点。
2. **B + 按值试算端点**：多一次往返、仍要客户端把「试算」拼进编辑路径，本质是产品否掉的预检写。
3. **只在读接口下发、写入/恢复响应不带**：同一 `Record` 类型会出现「有时有、有时没有」两个形状，
   而 `render` 是唯一的构造点；让写入响应也按写操作者的判定填，语义自洽且少一条分支。
4. **`can_write` 用 `omitempty` 或指针**：前端无法区分「不可写」与「未计算」，正是本票要消除的歧义；
   改为总是布尔 + 总是数组，代价是未覆盖的旧路径必须补齐（已由 `render`/`project` 两个漏斗保证）。

## 迁移与测试

- 无数据库迁移；`Record` 的 JSON 只增键，Go 侧零值就是「不可写/空集合」。
- 用例：`internal/records` 的 `TestFieldWritabilityMatchesFieldForbidden`、`TestFieldWritabilityExcludesServerAssigned`、
  `TestRowWritabilityMatchesWriteDecision`（列表与 `:query` 同源）、`TestWritabilityRequiresUpdateAction`
  （只读、只建、只改三种动作组合）、`TestWritabilityDriftIsBounded`（I1/I2/I3 三条不变量，I2 覆盖集合里
  不止一个字段）；`internal/io` 的 `TestImportDryRunAgreesWithWritability`（行级与字段级都与 batchUpdate、
  导入干跑同码）；`internal/search` 的权限用例额外断言搜索结果带同一份可写性。
- 红证据：实现前上述 records 五条与 io 一条全部失败（`record carries no can_write` / `can_write = <nil>`），
  实现后同一命令全绿；红输出随首个实现 commit 记录。
