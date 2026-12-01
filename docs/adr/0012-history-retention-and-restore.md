# 变更历史来自 operations，恢复是一次新的写入

状态：已采纳（M2，工单 04 / 08）

## 上下文

M1 已经把每个单元格改动写进 `operations`（字段级 `before`/`after`、`actor_id`、`request_id`、`seq`），但只用于协同补齐，按 `retention_hours`（默认 168 小时）清理，也没有任何接口把它变成「谁、何时、把 A 改成 B」。业务方一次误改只能靠 DBA 翻库（spec §1.1）。

要让历史可用，必须先回答三个问题：历史与协同补齐是不是同一个窗口（它们的正确值完全不同）；恢复是「把旧值写回去」还是「把整个记录快照换掉」；以及恢复本身要不要留痕。

## 决定

1. **历史直接读 `operations`，不引入快照表。** `GET /v1/records/{record_id}/history`（记录级，`x-pagination: none`）与 `GET /v1/tables/{table_id}/history`（表级，offset 分页）逐条返回 `seq`、`field_id`、`before`、`after`、`actor_id`、`request_id`、`at`。一次批量写入的多条 op 共享 `request_id`，响应**逐条返回不折叠**，保证每条都能定位。
2. **两个保留窗口，互不替代。** `collab.resume_max_ops`（默认 10,000 条）管断线补齐，超出改发 `snapshot_required`；`history.retention_days`（默认 180 天）管 `operations` 清理，清理任务按天跑并在清理前打点。
3. **字段可读性裁剪。** 不可读字段的条目**整体省略**（连 `before`/`after` 都不出现），响应带 `fields_omitted`——历史不能成为字段权限的后门。
4. **恢复是重放，不是回滚。** 对每个字段取目标 seq/时刻之前**最后一条 `cell_write` 的 `after` 值**；与当前值不同的字段生成新的 `cell_write`（`before`=当前值、`after`=目标值），记录 `version` 继续递增。已删字段跳过并在 `warnings` 说明。因此恢复永远向前走，历史里能看到这次恢复本身。
5. **记录级同步，表级异步。** `POST /v1/records/{record_id}/history:restore` 同步返回恢复后的记录；`POST /v1/tables/{table_id}/history:restore` 排队一个 job（202），影响记录数上限 10,000，超出 422 `limit.restore_records_exceeded`。表级恢复以单事务提交，其 `operations` 标记 `broadcast_status=suppressed`，提交后广播一条 `table_changed{reason:"restore"}` 摘要帧，而不是逐单元格广播。
6. **超出保留窗口明确报错。** 目标时刻早于保留窗口返回 422 `validation.history_unavailable` 并说明最早可恢复点——不允许「按不完整的日志恢复出一份看起来正确的数据」。
7. **恢复 = `writeRecord(ModeReplay)`，且必须先校验每条记录的历史完整性。** 恢复与创建、更新、逐单元格写入共用同一条写入流水线（[ADR-0014](0014-strategy-and-enforcement-in-one-layer.md)，工单 01），mode 只决定版本检查、行谓词求值点、是否落 `operations`、是否写审计、是否只算 diff 这五件事。重放之前逐条记录检查「它最早一条仍保留的 `cell_write` 是否还在窗口内」：不完整的记录**整条跳过**并进 `warnings`（`history.incomplete`），因为「没有保留的写入」不等于「目标值为空」——把两者混为一谈，一次合法请求就会把 180 天没被写过的记录的全部单元格清空。

## Consequences

- 历史可追溯到人（`actor_id`）与一次操作（`request_id`），误改可以精确定位与回退，不需要 DBA。
- 恢复是一次可见的写入：订阅者通过一条摘要帧知道「这张表刚被整体回退」，而不是收到成百上千条逐单元格广播；`suppressed` 也让协同补齐不会把一次恢复当成大量并发编辑。
- 由于 `operations` 只保留 180 天，超过窗口的历史会消失；这是存储成本与可恢复性的取舍，写进了部署与安全文档。
- 「恢复不能越过保留窗口」把不确定性变成了显式错误码，客户端可以据此提示用户改用备份。
- 逐条记录的完整性检查（决定 7）把「目标点在窗口内」与「这条记录在窗口内的历史够不够答」分开：前者是一条请求的合法性，后者是每条记录的可回答性。不完整的记录被跳过并告警，因此一次表级恢复不会因为表里有一条陈旧记录而整体失败，也不会为了「看起来成功」而清空它。
- 恢复不改变字段定义：已删字段被跳过并告警，因此恢复不会偷偷重建表结构。
- 与 [ADR-0009](0009-character-crdt-with-ygo.md) 的关系：文本恢复写的是渲染值，服务端会因渲染值与字符历史分歧而在下次载入时重建文档（`state_diverged` 告警），这是有意的：文本优先。
