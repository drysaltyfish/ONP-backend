# 查找引用字段 `lookup`

本文说明 `lookup` 字段类型：它经本表的一个关联字段单跳读取对端表某个字段的值，只读、不落库，
对应 `FEATURES.md` §9「数据模型」与 M2 规格 D4.5 / D4.6。

`lookup` 不是「复制一份数据」：它每次读取时按关联字段当前指向的记录去求值，所以对端改了值、
删了记录、换了字段可读性，引用方不需要重写任何东西。

## 定义

字段类型标识 `lookup`（`fieldtype.Lookup`），由 `internal/link` 通过公开注册口注册，**不在**
`fieldtype.M1()` 的 14 种基础类型里；组合期由 `link.Install()` 一次注册（同时注册 `link` 与
`duplex_link`）。

属性两项，都必填且都是字段 ID（26 字符 ULID）：

| 属性 | 含义 | 约束 |
|---|---|---|
| `link_field_id` | 本表的关联字段 | 必须是本表未删除的 `link` 或 `duplex_link` |
| `target_field_id` | 对端表的字段 | 必须是 `link_field_id` 目标表里未删除的字段 |

```json
{
  "name": "客户名称",
  "type": "lookup",
  "property": {
    "link_field_id": "01J...客户字段",
    "target_field_id": "01J...客户表的名称字段"
  }
}
```

- 未知属性与缺失属性都是 422 `validation.invalid`，`details.fields[].field` 为
  `property.<attr>`。
- 不可作主字段、不可开启唯一、不可开启必填：值在读取时才确定，服务端无法保证非空。
- 不在类型转换白名单：任何类型转成 `lookup`、或 `lookup` 转成别的类型，都是 409
  `field.type_mismatch`。
- 单元格只读：`lookup` 是服务端赋值类型，客户端写这个单元格是 422 `field.readonly`。
- 已存在的 `lookup` 可以修改属性（值不落库，换引用没有数据迁移），这一点与 `duplex_link` 不同。
- 关联字段被删除后，`lookup` 定义保留、值恒为 `null`：字段定义本身不级联删除，运维可以改指或删掉它。

## 深度限制：只允许一跳

`lookup` 只解析**一层**关系：本表记录 → 关联目标记录 → 目标记录的某个字段。以下两种写法都是
422 `validation.link_depth_exceeded`：

1. `link_field_id` 指向另一个 `lookup` 字段（lookup 引用 lookup）；
2. `target_field_id` 指向对端表的 `lookup` 字段（读它需要第二跳）。

`target_field_id` 指向对端表的 `link` / `duplex_link` 字段是**允许**的：那是一跳，读到的是对端
存的目标记录 ID（单值是字符串，多值是数组），不做二次展开。

## 读值

记录读（列表、单条、视图取数、协同快照）在投影之后把 `lookup` 单元格展开成：

```json
{ "id": "对端记录 ID", "value": "对端字段值", "dangling": false }
```

- **单值关联**（`link`）：一个对象；关联为空时是 `null`。
- **多值关联**（`duplex_link`）：对象数组，按存储顺序（存储集合已去重、按目标 ID 排序，所以同一个
  集合总是同一个数组）；关联为空时是 `null`。
- `id` 是对端记录 ID，即这次取值来自哪条记录。
- `value` 是对端字段的存储值（数字是十进制字符串、日期是规范 UTC 字符串、多选是选项 ID 数组…），
  与直接读对端表得到的存储形态一致。

裁剪规则（不满足即 `value = null`，绝不泄露对端行的存在性）：

| 情形 | `value` | `dangling` |
|---|---|---|
| 正常 | 对端字段值 | `false` |
| 调用者不能读对端表 | `null`（不探测目标行） | `false` |
| 调用者不能读对端字段 | `null` | `false` |
| 对端行落在调用者的行谓词之外 | `null` | `false` |
| 对端字段为空 | `null` | `false` |
| 对端记录被软删/被物理清理 | `null` | `true` |
| 对端表（或其应用）被删除 | `null` | `true` |

`dangling = true` 只表示「引用还在、对端没了」：`id` 保留，恢复对端记录或对端表后自动回到 `false`，
引用方不需要重写（沿用 M1 关联摘要的悬空语义）。

被裁掉的 `lookup` 字段（字段权限或视图 mask）不出现在响应里，也不产生任何对端查询。

### 恒定查询数

`lookup` 与 `link` 摘要**共用同一次对端表加载**：每个对端表 1 条 `tables`+`apps` 查询加 1 条
`records` 查询，整页共享。因此一页 100 条 `lookup` 记录的目标表查询数与一页 1 条完全相同
（`internal/link/lookup_test.go` 用计数 Querier 断言）。

## 筛选

`lookup` 可以筛选，编译成参数化的 `EXISTS` 子查询，与记录列表、聚合走**同一个行谓词注入点**
（`catalog.scopeClause`）：

```sql
EXISTS (SELECT 1 FROM record_links lk JOIN records t
           ON t.id = lk.target_record_id AND t.table_id = lk.target_table_id
          AND t.tenant_id = lk.tenant_id
         WHERE lk.table_id = $1 AND lk.tenant_id = $2 AND lk.field_id = $3
           AND lk.record_id = records.id AND lk.deleted_at IS NULL
           AND t.deleted_at IS NULL
           AND (<对端行谓词>)
           AND (<对端字段比较>))
```

- 关系事实源是边表 `record_links`（工单 02），走 `(table_id, record_id, field_id, target_record_id)`
  唯一索引；对端行谓词 AND 在子查询内部，所以**不可见的对端行不参与匹配**。
- 多值关联天然成立：只要有一个目标记录命中，整条记录命中。
- 所有客户端值都是参数，语句里唯一的字面量是来自存储定义的字段 ID 路径。
- 算子按**对端字段类型**的白名单收窄（`fieldtype.Registry` 的算子矩阵）：对端是数字字段时
  `contains` 是 422 `validation.operator_not_supported`，`gt`/`between` 可以。
- `is_empty` 表示「没有任何可见的对端值」，它同时覆盖「关联为空」「对端字段为空」「对端行不可见」；
  `is_not_empty` 是它的补集。
- 对端表或对端字段不可读时，筛选**失败闭合**：`is_empty` 命中全部记录，其他算子一条都不命中，
  并且不探测对端行是否存在。

## 排序与聚合

- 排序：422 `validation.sort_not_supported`，`details.field` 指出字段。`lookup` 的值是按行跨表
  算出来的，没有可排序的存储形态。
- 聚合：422 `validation.aggregate_not_supported`（分组维度与度量都拒绝）。

## 错误码

| 场景 | 码 | HTTP |
|---|---|---|
| 缺属性、属性不是字段 ID、`link_field_id` 不是本表关联字段、`target_field_id` 不在对端表、未知属性 | `validation.invalid`（`details.fields[]`，`field` 为 `property.<attr>`） | 422 |
| `link_field_id` 指向 `lookup`，或 `target_field_id` 是对端表的 `lookup` | `validation.link_depth_exceeded` | 422 |
| 写 `lookup` 单元格 | `field.readonly` | 422 |
| 按 `lookup` 排序 | `validation.sort_not_supported`（`details.field`） | 422 |
| `lookup` 参与聚合 | `validation.aggregate_not_supported` | 422 |
| 算子不在对端字段类型的白名单 | `validation.operator_not_supported`（`details.field` 为 `lookup` 字段） | 422 |
| 把 `lookup` 转成别的类型 | `field.type_mismatch` | 409 |

## 接线（`internal/app` 已接线）

```go
// 1) 注册类型：link.Install() 同时注册 link / duplex_link / lookup，
//    必须在 data.New / records.New / query.New 之前。
if err := link.Install(); err != nil {
    return err
}

// 2) 定义校验：与 02 的镜像 hook 共用同一个 Hooks 值，不要整体覆盖。
linkValidator := link.NewFieldValidator()
hooks.ValidateField = linkValidator.ValidateField

// 3) 读值：与 link 摘要同一个装饰器，lookup 复用它的对端表加载，不额外发语句。
query.New(query.Deps{
    // ...
    Decorator: link.NewDecorator(link.Deps{
        Registry: fieldtype.Default(), Targets: recordsSvc, Querier: pool,
    }),
})
```

筛选编译不需要额外接线：`query.Service` 在编译前用 `records.ReadScope` 解析被引用的 `lookup`
字段的对端元数据（对端字段定义、可读字段集、行谓词），只为筛选/行谓词实际引用到的 `lookup` 字段
解析，其他请求不付代价。

## 已知限制

- **依赖的关联字段被裁剪时值为 `null`**：`lookup` 从投影后的关联单元格取目标 ID，若视图 mask 或
  字段权限把关联字段裁掉而 `lookup` 仍可见，装饰器没有 ID 可解析，值是 `null`（不额外回表读关联
  单元格）。
- **筛选读边表、读值读派生快照**：筛选走 `record_links`（唯一事实源），读值走 `records.data` 里
  的派生快照（沿用 M1 的读路径性能约定）。每日修复任务保证两者一致；修复任务运行前若两者已经
  分叉，筛选与读值可能短暂不一致。
- **对端表不可读时 `dangling = false`**：与 `link` 摘要同一立场，不探测无权限目标行的存在性。
- **不支持 rollup / count / 条件汇总**：M2 只交付单字段取值；聚合一律 422。
- **`lookup` 不参与搜索索引**（搜索是工单 17 的范围），也不进入 xlsx 导出的原生类型（工单 16）。
