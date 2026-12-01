# 关联字段：单向 `link` 与双向 `duplex_link`

本文说明 `internal/link`、两种关联字段的读写形状、关系边表 `record_links` 的存储约定与
悬空语义，对应 `FEATURES.md` §9「数据模型」（F-MDL-009 / F-MDL-010）。

关联字段引用同应用另一张表的记录，读取时给出被引用记录的摘要而不复制数据；被引用记录删除后
引用标记为悬空，不级联删除引用方，也不静默丢值。

- `link`：单值，M1 交付（工单 11）。存储值是一个目标记录 ID。
- `duplex_link`：多值，M2 交付（工单 02）。存储值是有序、去重的目标记录 ID 数组；建立时在
  对端表自动创建镜像字段，两侧互为镜像。

## 唯一事实源：`record_links` 边表

关系的事实源是边表 `record_links`，`records.data` 里的关联值只是**派生快照**。

```sql
-- 一行一条有向边：某条记录的某个关联字段指向目标表的一条记录。
record_links (id, tenant_id, app_id, table_id, record_id, field_id,
              target_table_id, target_record_id, created_at, updated_at, deleted_at)

-- 同一字段同一目标只有一条未删除的边。
UNIQUE (table_id, record_id, field_id, target_record_id) WHERE deleted_at IS NULL
-- 反向读：谁引用了我。
INDEX (target_table_id, target_record_id) WHERE deleted_at IS NULL
```

双向关联的两侧各有一行边（正向一行、镜像一行），所以每一侧的派生快照都能从**自己这一侧**的
边重建，不需要跨表拼接。

## 写路径：边表写入 → 派生快照

写路径只允许一个顺序，由 `records.RelationMaintainer` 接缝保证：

1. 业务事务内、字段值校验之后（`records.writeSession`），把提交的集合当作**期望边集**；
2. 与已有边比较，删除离开集合的边、插入新边（双向关联同时插入对端的镜像边）；
3. 从边表重算该字段的值并写入 `records.data`；
4. 双向关联在同一事务内重算受影响对端记录的镜像字段快照。

因此「提交了什么」只决定增删，「存了什么」永远来自边表；提交值与边表不会分别写两处。
创建记录、更新记录与协同单元格写入（`records.ApplyCell`）三条入口都走同一个接缝。

多值字段的存储形状固定：去重、按目标记录 ID 排序，所以同一个集合总是同一个数组；空集合清除
该单元格。单值 `link` 存储目标 ID 字符串，清空同样删除键。

写事务内还会校验目标：目标表存在、未删除、同租户同应用；目标记录存在、未删除且在调用者对该
目标表的读范围内（行谓词内）。任一不满足 → 422 `validation.link_target_invalid`，不区分不存在、
已删除与无权限，避免探测。校验失败整条/整批回滚，边表不会留下半份写入。

对端记录的派生快照变化会递增该记录的 `version`（值没变则不更新）：它确实变了，旧版本号
不应被当作最新。

### M1 数据的回填

迁移 `0011_record_links` 把已有的 M1 `link` 单元格一次性回填成边：

```sql
SELECT link_backfill_record_links();              -- 全库回填（迁移与运维）
SELECT link_backfill_record_links($1, $2);        -- 只回填某张表的一个字段（恢复字段时）
```

函数是幂等的：主键与唯一索引共同吸收重复运行（`ON CONFLICT DO NOTHING`），连续跑两次不会
多出边，也不会改动任何存储值。迁移末尾校验每个关系单元格都有边，不一致即中止迁移并输出差异
样本（`table/record/field` 与目标 ID），所以「半回填」的库不会被当成一致的库。

## 读路径

记录读仍从 `records.data` 取关联值（性能不变），`internal/query` 的装饰器在投影之后把它展开成
摘要：

```json
{ "<link_field_id>": { "id": "<target_record_id>", "label": "被引用记录主字段值", "dangling": false } }
{ "<duplex_field_id>": [ { "id": "...", "label": "...", "dangling": false }, ... ] }
```

- `label` 是目标记录的主字段值；调用者无目标表读权限、无主字段读权限，或目标行落在行谓词之外
  时为 `null`。
- `dangling` 在目标记录被软删除、被物理清理、目标表被删除（或目标表所属应用被删除）时为 `true`；
  恢复目标记录或目标表后自动回到 `false`，无需重写引用方。
- 目标表不可读时不探测目标行是否存在：`label = null`、`dangling = false`。摘要只报告调用者
  有权观察的事实。
- 被裁掉的关联字段（字段权限或视图 mask）不出现在响应里，也不产生任何目标表查询。

批量读取与 N+1：装饰器按目标表分组，每个目标表 1 条 `tables`+`apps` 查询加 1 条 `records` 查询，
整页共享，与页大小无关（`internal/link/summary_test.go` 用计数 Querier 断言）。

反向读（谁引用了我）走 `(target_table_id, target_record_id)` 索引；M2 的查找引用字段（工单 09）
在这条索引上求值。

## 字段定义

- 类型标识：`link`（`fieldtype.Link`）与 `duplex_link`（`fieldtype.DuplexLink`），由
  `internal/link` 通过公开注册口注册，**不在** `fieldtype.M1()` 的 14 种基础类型里：

  ```go
  link.Install() // 组合期调用一次，注册 link 与 duplex_link
  ```

  重复注册返回错误：注册表拒绝覆盖已有声明，重复注册属于组合 bug。
- 属性：`target_table_id` 必填（26 字符 ULID）；`duplex_link` 另有 `symmetry_of`（镜像字段 ID，
  由服务端生成）。未知属性与缺失属性都是 422 `validation.invalid`，`details.fields[].field` 为
  `property.<attr>`。
- 定义阶段校验（`data.Hooks.ValidateField`）：目标表必须存在、未删除、其应用未删除，且与当前表
  同租户同应用；否则 422 `validation.invalid`，`details.fields[0].field = property.target_table_id`。
  跨租户、跨应用、不存在、已删除的目标表共用这一个错误，不泄露目标表是否存在。
- 限制：两者都不可作主字段、不可开启唯一；`duplex_link` 不可排序（422
  `validation.sort_not_supported`）；可以必填。
- 不在类型转换白名单：文本等类型转为关联、关联转为其他类型都返回 409 `field.type_mismatch`。
- 已存在的 `duplex_link` 不可修改属性（目标表与镜像指针都绑在定义上），改名、描述、必填开关不受
  影响——那些改动不进入定义校验钩子。要换目标表请删除后重建。
- 目标表被删除后字段保留并进入悬空状态；改名、调整顺序、删除、恢复都不受影响——hook 只在类型或
  属性变化时运行，否则目标表一删字段就改不动了。

## 双向关联的反向字段

在 A 表建 `duplex_link` 指向 B 时，同一个事务在 B 表创建镜像字段：

- 镜像字段类型同为 `duplex_link`，`property.target_table_id = A`、`property.symmetry_of = 正向字段 ID`；
- 正向字段的 `property.symmetry_of` 被写为镜像字段 ID，两字段互指；
- 镜像字段名默认取**源表名**；对端表已有同名字段时追加序号（`订单`、`订单 2`）；
- 镜像字段的位置、表达式索引、字段计数与重名判定都由 data 切片负责（`data.PeerField`），
  领域决策留在 link 切片。

删除任一字段都在同一事务内删除对端字段与两侧的边；镜像字段不进入归档表（脱离正向字段没有
意义）。改名与描述不联动，各自独立。

## 一致性与清理

- **每日修复任务**（`link.Repairer`，`app.Run` 在保留清理之后运行）：逐关系字段比较边表派生值与
  `records.data` 快照（单值、多值各一条批量语句，每批 500 条），发现差异即按边表重写快照，并按
  租户发出 `link.repair` 告警记录修复条数。任务幂等：一致的表不产生更新与告警。测试与运维可用
  `Runtime.Link.Run(ctx)` 手工触发。
- **保留清理**（`data.PurgeExpired`）：物理清理过期表之前调用 `data.Hooks.PurgeRelations`，删除
  指向被清理表的边，以及字段定义已不存在的边。
- 目标记录软删、目标表软删都不删除边：引用保留并标记悬空（沿用 M1 语义）。目标表被**物理**清理
  后，指向它的边被清理，下一次修复任务会把失去边的快照清空。
- 删除关联字段会删除它的边；恢复单值 `link` 字段时按字段回填边（`link_backfill_record_links`）。
  双向关联字段不可恢复：镜像字段已随之删除，恢复会得到没有对端的定义。

## 筛选与排序

- `link`：算子 `eq/neq/is_empty/is_not_empty`，按存储的 ID 比较；比较算子不匹配缺失值，
  `is_empty` 才是「未设置」。索引策略 `btree_text`。
- `duplex_link`：算子 `eq/neq/is_empty/is_not_empty/has_member/has_all`。`eq` 判断目标 ID 是否在
  存储的数组里（筛选只读派生快照，不查边表），`has_member`/`has_all` 按集合判断。索引策略 `gin`。
- 排序：两者都不支持，422 `validation.sort_not_supported`，`details.field` 指出字段。

## 错误码

| 场景 | 码 | HTTP |
|---|---|---|
| 缺 `target_table_id`、目标表不存在/跨应用/跨租户/已删除 | `validation.invalid`（`details.fields[]`） | 422 |
| 目标记录不存在/已删除/不可见/跨租户，目标表已删除 | `validation.link_target_invalid`（`details.field`） | 422 |
| 批量中某条关联非法 | `validation.link_target_invalid` + `details.index` | 422 |
| 启用唯一、主字段转向关联、未知属性 | `validation.invalid` / `field.type_mismatch` | 422 / 409 |
| 按关联字段排序 | `validation.sort_not_supported`（`details.field`） | 422 |
| 关联类型转换 | `field.type_mismatch` | 409 |
| 修改已有双向关联的属性 | `validation.invalid`（`details.fields[]`） | 422 |
| 恢复已删除的双向关联字段 | `validation.invalid`（`details.fields[]`） | 422 |
| 算子不在白名单 | `validation.operator_not_supported` | 422 |

## 接线（`internal/app` 已接线，见下）

```go
// 1) 关系维护器只依赖 registry + idgen，无环，先于 records 构造。
relationMaintainer := link.NewMaintainer(link.Deps{Registry: registry, IDs: idgen.Or(ids)})

// 2) 记录服务：无环接缝是构造输入；collab 反向依赖 records，所以 publisher 后置绑定。
recordsSvc, err := records.New(records.Deps{
    /* ... Pool/... */
    Relations: relationMaintainer,
})

// 3) 写入阶段校验：Prepare 在写事务外解析目标表授权，Validate 在事务内查目标记录。
//    link 反向 import records，所以这是唯一必须后置的接缝；records.Ready() 校验它。
recordsSvc.BindFieldValidator(link.NewValueValidator(link.Deps{
    Registry: registry, Targets: recordsSvc,
}))

// 4) 定义阶段 hook：与 09/17 的 hooks 组合成一份后只安装一次，不要整体覆盖。
linkValidator := link.NewFieldValidator()
linkHooks := link.NewMirrorHooks()
hooks := viewsSvc.Hooks()                       // 09 的 TableCreated / FieldsReordered
hooks.ValidateField = linkValidator.ValidateField
hooks.FieldCreated = linkHooks.FieldCreated     // 02：创建镜像字段
hooks.FieldDeleting = linkHooks.FieldDeleting   // 02：联动删除对端与边
hooks.FieldRestored = linkHooks.FieldRestored   // 02：恢复后回填边
hooks.PurgeRelations = linkHooks.PurgeRelations // 02：清理过期边
hooks.FieldDeleting = search.ChainFieldDeleting(hooks.FieldDeleting, searchSvc.FieldDeleting) // 17
hooks.FieldRestored = search.ChainFieldRestored(hooks.FieldRestored, searchSvc.FieldRestored) // 17
dataSvc.SetHooks(hooks)

// 5) 读取摘要：每个目标表两条查询，整页共享；作为 query.Deps.Decorator 构造输入。
querySvc, err := query.New(query.Deps{
    Pool: pool, Log: log, Records: recordsSvc, Config: cfgSvc, CursorSecret: cfg.CursorSecret,
    Decorator: link.NewDecorator(link.Deps{
        Registry: registry, Targets: recordsSvc, Querier: pool,
    }),
})

// 6) 每日一致性修复。
repair := link.NewRepairer(link.RepairDeps{Pool: pool, Alert: auditSvc, Log: log})
```

`internal/app/build.go` 已按上述顺序接线：顺序由 `Deps` 类型保证（无环依赖是构造输入），
不再由注释保证。`link.Install()` 已随票 06 删除，注册表在 `app.Build` 建一次。

唯一的后置接缝是 `records.BindFieldValidator`（link 反向 import records，构造期给不出）；
`app.Build` 在装配末尾用 `records.Ready()` 校验它。`query.Deps.Decorator` 直接作为构造输入，
`query.SetDecorator` 只保留给语句计数用例替换 querier。`Targets` 只要求
`ReadScope(ctx, tableID)`，`*records.Service` 已实现。

## 已知限制

- 目标表不可读时 `dangling = false`：摘要不探测无权限目标行的存在性，避免用悬空标志泄露删除状态。
- 对端记录的派生快照更新只递增 `version` 并刷新 `updated_at`，不写 `operations`、不广播：协同客户端
  会在下一次写入时因版本冲突重新拉取，而不是实时收到反向关联变化。
- 单值 `link` 与双向关联共用同一张边表，但只有双向关联维护对端；`link` 是单向引用。
- 恢复已删除的双向关联字段被拒绝（镜像字段已删除，恢复会得到没有对端的定义）；单值 `link` 可以恢复。
- 不做数据库外键与引用完整性约束：目标记录被物理清理后引用保留并标记悬空，直到目标表被物理清理。
- 写入校验按记录进行（一次写入内按目标表缓存目标表状态）：1000 条批量各带关联时仍是逐条校验，
  没有跨记录合并。
- 写入响应（create/update/batch 的 `record.data`）返回存储形态（单值 ID 字符串、多值 ID 数组），
  读取响应才返回摘要对象。
