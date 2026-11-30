# 实时协同协议（WebSocket）

协同通道独立于 REST，不在 `docs/api/openapi.yaml` 描述。决策背景见 `docs/adr/0002-server-authoritative-collaboration.md`。

## 建连

```
GET /v1/collab?table_id=<id>
Authorization: Bearer <access_token>
Upgrade: websocket
```

握手期校验令牌与表级读权限；失败直接 403，不升级。成功后服务端下发 `hello`。

## 消息

所有消息为 JSON，含 `type` 与可选 `id`（客户端生成的请求关联 ID）。

| 方向 | type | 载荷 | 说明 |
|---|---|---|---|
| S→C | `hello` | `{table_id, seq, session_id}` | 建连确认，`seq` 为当前表序号 |
| C→S | `op` | `{record_id, field_id, base_version, value}` | 单元格写入意图 |
| S→C | `op_applied` | `{seq, record_id, field_id, value, version, actor_id}` | 写入生效并广播（含发起者） |
| S→C | `conflict` | `{record_id, field_id, current_version, current_value}` | 版本冲突，不覆盖 |
| S→C | `error` | `{code, message}` | 单条操作失败，连接保持 |
| C→S | `resume` | `{since}` | 断线补齐请求 |
| S→C | `ops` | `{ops[]}` | 增量操作列表 |
| S→C | `snapshot` | `{records[], seq}` | 增量窗口不足时的全量快照 |
| C→S | `presence` | `{state}` | 在线状态（节流） |
| C→S | `cursor` | `{record_id, field_id, offset}` | 光标（节流，不落库） |

## 语义

- `seq` 在单表内单调递增、无空洞；客户端据此判断是否漏收。
- 不可合并类型按服务端接收序裁决（后写胜），被覆盖值进审计；文本类走合并，首版段落级、后续字符级。
- 幂等：`op` 可带 `id`，服务端对同一 `id` 只生效一次。
- 限流：单连接发送速率、待发队列、租户连接数均有阈值；超限先丢弃 presence，再拒绝写并断开。
- 心跳：客户端每 20s 发 ping，服务端 60s 无消息视为离线。