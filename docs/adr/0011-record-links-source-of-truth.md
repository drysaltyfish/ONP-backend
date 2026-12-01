# record_links 是关系的唯一事实源，jsonb 里的 link 值是派生快照

状态：已采纳（M2，工单 02）

## 上下文

M1 的关联字段把目标记录 ID 直接存在 `records.data` 的 jsonb 里，没有边表、没有反向索引。这带来三个后果：被引用方无法回答「谁引用了我」；删除目标记录后引用方只能靠摘要装饰器标注悬空，无法反向清理；批量写入时同一关系可能出现在两处并互相矛盾（spec §1.2）。

M2 要交付双向关联（A→B 自动在 B 建反向字段）与查找引用，两者都需要「按目标反查」「按字段枚举边」这两类查询——这只能靠关系表，不能靠 jsonb 扫描。但读取性能又不能退化：记录列表仍应从 `records.data` 一次取出 link 值。

## 决定

1. **新增边表 `record_links`**：`tenant_id`、`app_id`、`table_id`、`record_id`、`field_id`、`target_table_id`、`target_record_id`，软删除。同一字段同一目标唯一（`(table_id, record_id, field_id, target_record_id) where deleted_at is null`）；反向查询走 `(target_table_id, target_record_id) where deleted_at is null`；按记录枚举走 `(table_id, record_id) where deleted_at is null`。
2. **写路径只允许「边表 → 派生」。** 同一事务内先写/删边，再重算该字段在 `records.data` 里的值（派生缓存）；禁止「分别写两处」。`records.data` 的 link 值是**派生快照**，不是第二个事实源。
3. **读路径保持 M1 的性能。** 记录读仍从 `records.data` 取 link 值；摘要装饰器按目标表批量补 label，维持恒定查询数；反向读通过边表的反向索引。
4. **双向关联是同一对象的两侧。** 在 A 表建 `duplex_link` 指向 B 时，同事务在 B 表创建反向字段（`property.symmetry_of` 指回 A 的字段、`property.target_table_id` 指回 A 表），两字段互为镜像；删除任一字段联动删除对端；改名/改描述不联动。反向字段不可作主字段、不可唯一、不可排序。
5. **回填可重入、可校验。** 迁移按 `(table_id, record_id, field_id)` 幂等 upsert 把 M1 的 link 值写进边表，回填后跑校验计数，不一致即失败并给出差异样本——迁移不能只「尽力而为」。
6. **漂移有自动修复。** 每日修复任务扫描边表与 jsonb 派生值的差异，**自动修复**并告警记录修复条数（不只报告）。
7. **目标侧删除沿用 M1 语义。** 目标记录软删 → 边保留、摘要 `dangling=true`；目标表删除 → 边保留并标记 `target_table_deleted`，字段值降级为悬空；物理清理任务同时清理过期边。

## Consequences

- 「谁引用了我」变成索引查询，双向关联与反向字段因此可实现；删除正向字段联动删除反向字段，表结构不会留下孤儿。
- 由于派生值只由边表重算，任何「有人直接改 jsonb」的历史路径都是错误来源，因此统一一致性修复任务成为常态运维动作，而不是应急手段。
- 数据迁移的可重入是这个决定的前提：回填在失败后可以安全重跑，多实例/多次启动不会重复插边（唯一约束 + upsert）。
- 悬空引用仍然是「保留引用、摘要不可用」而不是级联删除：数据不会因为一次误删而不可恢复，代价是运维必须知道 `dangling` 的含义（见 [GLOSSARY.md](../../GLOSSARY.md)）。
- 与 [ADR-0010](0010-lookup-single-hop.md) 的关系：lookup 的筛选编译成对 `record_links` 的 EXISTS 子查询，只读边表，不写。
- 边表与控制面（`fields.property`）都要维护镜像字段：镜像在同一个事务里创建，因此不存在「先建正向再补反向」的中间态。
