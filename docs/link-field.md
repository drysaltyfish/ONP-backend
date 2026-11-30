# 单向关联字段（11）

本文说明 `internal/link`、link 字段的读写形状与悬空语义，对应工单
`.scratch/m1-core/issues/11-link-field.md`（F-MDL-009）。关联字段引用同应用另一张表的
**一条**记录，读取时给出被引用记录的摘要而不复制数据；被引用记录删除后引用标记为悬空，
不级联删除引用方，也不静默丢值。

## 字段定义

- 类型标识 `link`（`fieldtype.Link`），由 `internal/link` 通过公开注册口注册，**不在**
  `fieldtype.M1()` 的 14 种基础类型里：

  ```go
  link.RegisterFieldType(fieldtype.Default()) // 组合期调用一次，或 link.Install()
  ```

  重复注册返回错误：注册表拒绝覆盖已有声明，重复注册属于组合 bug。
- 属性：`target_table_id` 必填（26 字符 ULID）。未知属性与缺失属性都是 422
  `validation.invalid`，`details.fields[].field` 为 `property.<attr>`。
- 定义阶段校验（`data.Hooks.ValidateField`）：目标表必须存在、未删除、其应用未删除，且与当前表
  同租户同应用；否则 422 `validation.invalid`，`details.fields[0].field = property.target_table_id`。
  跨租户、跨应用、不存在、已删除的目标表共用这一个错误，不泄露目标表是否存在。
- 限制：不可作主字段、不可开启唯一；不可排序（422 `validation.sort_not_supported`）；可以必填。
- 不在类型转换白名单：文本等类型转为 link、link 转为其他类型都返回 409 `field.type_mismatch`。
- 目标表被删除后字段保留并进入悬空状态；改名、调整顺序、删除、恢复都不受影响——hook 只在类型或
  属性变化时运行，否则目标表一删字段就改不动了。

## 值语义

写入（`POST/PATCH .../records`、`records:batchCreate/batchUpdate`、`records:validate`）：

- 接受 `"<record_id>"` 或 `{"id": "<record_id>"}`（对象里的其他成员被忽略），统一归一化为字符串；
  `null` 清空该字段（从 `data` 中删除键）。
- 写入事务内校验：目标记录存在、未删除、同租户同应用，且在调用者对该目标表的读范围内（行谓词内）。
  任一不满足 → 422 `validation.link_target_invalid`，`details.field` 指向该字段；不区分不存在、
  已删除与无权限，避免探测。
- 校验在业务事务内执行，失败整条/整批回滚；批量失败返回 `details.index` 指向首条失败项。
- 更新只重新校验真正变化的值，因此把悬空值原样回传不会让改名等更新失败。
- 干跑复用同一校验器，不落库、不分配序号。

读取（`GET .../records`、`POST .../records:query`、`GET .../records/{rid}`）：

```json
{ "<field_id>": { "id": "<target_record_id>", "label": "被引用记录主字段值", "dangling": false } }
```

- `label` 是目标记录的主字段值；调用者无目标表读权限、无主字段读权限，或目标行落在行谓词之外时为 `null`。
- `dangling` 在目标记录被软删除、被物理清理、目标表被删除（或目标表所属应用被删除）时为 `true`；
  恢复目标记录或目标表后自动回到 `false`，无需重写引用方。
- 目标表不可读时不探测目标行是否存在：`label = null`、`dangling = false`。摘要只报告调用者有权观察的事实。
- 被裁掉的关联字段（字段权限或视图 mask）不出现在响应里，也不产生任何目标表查询。

筛选与排序：

- 算子 `eq/neq/is_empty/is_not_empty`，按存储的 ID 比较。比较算子不匹配缺失值，`is_empty` 才是"未设置"
  （与规格的参数化 SQL 空值语义一致）。
- 排序不支持：422 `validation.sort_not_supported`，`details.field` 指出字段。
- 索引策略为 `btree_text`：字段创建时在 `(table_id, data->'<field_id>')` 上建部分表达式索引，`eq/neq` 可命中。

## 批量读取与 N+1

`internal/query` 的装饰器按目标表分组：每个目标表 1 条 `tables`+`apps` 查询，加 1 条 `records` 查询，
整页共享。一页 1000 条指向同一目标表的引用共 2 条语句，与页大小无关
（`internal/link/summary_test.go` 用计数 Querier 断言）。

## 错误码

| 场景 | 码 | HTTP |
|---|---|---|
| 缺 `target_table_id`、目标表不存在/跨应用/跨租户/已删除 | `validation.invalid`（`details.fields[]`） | 422 |
| 目标记录不存在/已删除/不可见/跨租户，目标表已删除 | `validation.link_target_invalid`（`details.field`） | 422 |
| 批量中某条关联非法 | `validation.link_target_invalid` + `details.index` | 422 |
| 启用唯一、主字段转向 link、未知属性 | `validation.invalid` / `field.type_mismatch` | 422 / 409 |
| 按关联字段排序 | `validation.sort_not_supported`（`details.field`） | 422 |
| 关联类型转换 | `field.type_mismatch` | 409 |
| 算子不在白名单 | `validation.operator_not_supported` | 422 |

## 接线（`internal/app` 已接线，见下）

```go
// 1) 注册类型：必须在 data.New / records.New / query.New 之前（它们默认取 fieldtype.Default()）。
if err := link.Install(); err != nil {
    return err
}

// 2) 定义阶段 hook：与 09 的 hooks 组合，不要整体覆盖。
linkValidator := link.NewFieldValidator()
hooks := viewsSvc.Hooks()                 // 09 的 TableCreated / FieldsReordered
hooks.ValidateField = linkValidator.ValidateField
dataSvc.SetHooks(hooks)

// 3) 写入阶段校验：Prepare 在写事务外解析目标表授权，Validate 在事务内查目标记录。
recordsSvc.SetFieldValidator(link.NewValueValidator(link.Deps{
    Registry: fieldtype.Default(), Targets: recordsSvc,
}))

// 4) 读取摘要：每个目标表两条查询，整页共享。
querySvc, err := query.New(query.Deps{
    Pool: pool, Log: log, Records: recordsSvc, Config: cfgSvc.Limits(), CursorSecret: cfg.CursorSecret,
    Decorator: link.NewDecorator(link.Deps{
        Registry: fieldtype.Default(), Targets: recordsSvc, Querier: pool,
    }),
})
```

`internal/app/app.go` 已按上述顺序接线（视图服务在 `data` 之后构造，hooks 在 `SetHooks` 前合并）；
`link.Install()` 只在组合期调用一次——重复注册会返回错误，启动失败。

`records.SetFieldValidator` 与 `query.SetDecorator` 是后置接缝：也可以在 `records.Deps.FieldValidator`
与 `query.Deps.Decorator` 里直接给出。`Targets` 只要求 `ReadScope(ctx, tableID)`，`*records.Service` 已实现。

## 已知限制

- 目标表不可读时 `dangling = false`：摘要不探测无权限目标行的存在性，避免用悬空标志泄露删除状态。
- 单值关联。双向关联、反向索引、查找引用、按 label 搜索留到 M2。
- 不做数据库外键与引用完整性约束：目标被过期清理后引用保留并标记悬空。
- 写入校验按记录进行（一次写入内按目标表缓存目标表状态）：1000 条批量各带关联时仍是逐条校验，没有跨记录合并。
- 写入响应（create/update/batch 的 `record.data`）返回存储形态的 ID 字符串，读取响应才返回摘要对象。
