# 字符级协同文本（CRDT）

本文说明文本字段的字符级合并：Yjs 线格式、文档粒度、`text_crdt` 存储与压缩、状态向量补齐、
降级路径与客户端接入。对应 `FEATURES.md` §4「实时协同」与 M2 规格 D5.1–D5.5；协议帧见
`docs/api/collab-protocol.md`，实现在 `internal/crdt`（文档封装）与 `internal/collab`（通道）。

M1 的文本合并是段落级三段合并（`merge3`）：同一段落双方都改时保留服务端值，字符级改动会整段丢失。
M2 用一个 Yjs 兼容的 CRDT 文档替代它：并发插入/删除任意位置都收敛，不静默丢输入，断线用状态向量
精确补齐。`merge3` 只作为降级路径保留。

## 文档粒度：一个 `(record, field)` 一个文档

每个文本**单元格**一个 `crdt.Doc` + 一个 `Y.Text` 根（根名 `text`），对应一个
`(table_id, record_id, field_id)` 键。这条约束是硬的：

- 单元格是字段权限、行谓词、审计与 `operations` 的粒度，文档大于单元格就无法与它们对齐；
- 一条记录的多文本字段如果共享一个文档，一个字段的合并会牵动另一个字段的版本与权限判定；
- 文档粒度等于单元格，才可能「只重算这一格」。

## 存储：快照 + 增量

| 表 | 内容 |
|---|---|
| `text_crdt` | 压缩快照：`state`（完整 V1 update）、`state_vector`、`through_seq`（快照覆盖到的表序号） |
| `text_crdt_updates` | 快照之后的增量：`(table_id, record_id, field_id, seq)` → `update` |

`text_crdt` + `text_crdt_updates` 是文本的**事实源**；`records.data` 里的文本是渲染快照（派生）。
不变量：任何派生数据都能从事实源重建，文本从 `state` 加 `seq > through_seq` 的增量按序应用得到。

### 写路径：仲裁在锁内重读

一次 `op{text_update}` 只有一个落点：`collab.applyText`。顺序固定，**调用方不再读一份记录快照传进来**
（`op{value}` 的段落级合并仍走写路径，但同样要求能读到当前值，见下节）：

1. 加该文档的进程内锁（同一单元格的并发 op 串行）；
2. **锁内重读**表定义与记录：`current`（当前渲染值）与版本都取自锁内的这次读，
   不再沿用调用方在锁外读到的快照；
3. 读快照与增量，重建成内存文档（载入即校验：解码失败、或渲染值与锁内 `current` 不一致 → 重建，见下）；
4. 应用客户端增量；
5. 渲染文本；
6. 以**普通 `cell_write`** 经 `records.ApplyCell` 写回 `records.data`：字段写权限、行谓词、
   必填/类型/唯一/长度校验、记录软删校验、版本、表序号、`operations` 与审计全部照旧；
7. 写成功后把增量按该操作的 `seq` 追加进 `text_crdt_updates`（`ON CONFLICT DO NOTHING`，
   重复投递同一 `op.id` 不会重复记账），需要时压缩。

协同通道没有第二条记录写路径：它只拥有 `text_crdt*` 这对事实表。

第 2 步是这条路径的不变量：判定基线用的值、以及写回时被覆盖的值，必须是同一时刻的同一个值。
两个连接的 op 若都用各自锁外的快照判「文档是否与渲染值分歧」，后进入锁的那个会把前一个的增量
判成分歧，用旧值重建文档并整格覆盖——字符随之丢失，且 `saveText(seeded)` 会把前一个增量删掉。
把重读放进锁内之后，分歧判定只可能由**文档之外**的写入（REST 更新、历史恢复）触发。

接口上这条不变量是强制的：`applyText(ctx, textRequest)` 不接收记录快照，`textResult` 显式返回
`MergeReport` 与 `BaselineStatus`（基线是否完好、降级原因），广播提示作为 `records.Publish` 的
显式参数传入，不再藏在 context 里。

第 6 步是授权与软删的唯一裁决点，所以增量永远在写成功后落账：写被拒绝（403、行谓词、记录已删）
时不会留下只存在于文档里的字符。反过来，第 7 步失败只丢这一笔增量的字符身份（文本已在
`records.data`），下一次载入会因渲染值不一致而重建并给出降级告警；客户端重投同一 `op.id` 时因为
序号相同，增量会被补齐。

### 压缩

阈值：增量条数 ≥ 200 **或** 增量字节 ≥ 512 KiB（`crdt.DefaultCompactUpdates` /
`crdt.DefaultCompactBytes`）。触发时在**同一个事务**里写新快照（`state`/`state_vector`/
`through_seq` = 本次操作序号）并删除 `seq <= through_seq` 的增量。

因此任一瞬间的表状态都自洽：要么「快照 N + 其后增量」，要么「快照 N+1」。压缩后重建文本的
成本是一份快照，而不是全部历史。

### 与 `records.data` 的分歧检测

载入时比较文档渲染值与当前 `records.data`：两者不一致说明文本被文档之外的写路径改过
（REST 更新、历史恢复、段落级合并的旧客户端）。此时丢弃存量的字符历史、以 `records.data`
为新基线重建文档，并在响应 `warnings` 中说明。理由：`records.data` 是用户看到的文本，字符身份
可以重建，文本不能丢。

协同通道自己处理「非文档写入」：走段落级合并的旧式 `op{value}` 写成功后，直接删除该单元格的
`text_crdt*` 行，下一次文本 op 从新值重新播种，避免把旧字符历史当成新值的基线。

## 状态向量补齐

客户端断线重连只需一条请求：

```json
{"type":"text_state","record_id":"01J...","field_id":"01J...","state_vector":"<base64>"}
```

服务端回 `text_update`（只含该状态向量之后的部分）或 `text_snapshot`（完整文档）。取全量的条件：

- 客户端没带上状态向量（首次同步）；
- 服务端不得不重建文档（丢基线、状态损坏、与 `records.data` 分歧）——此时任何增量对齐都不可信；
- 增量大于 512 KiB（落后过多，一次补完会把连接队列打满）。

`text_snapshot` 的语义是**替换**本地文档（不是 merge）：客户端应据此重建本地 `Y.Doc`，否则重建过
的服务器谱系会与本地残留历史叠加成重复文本。`text_state` 的请求方必须对记录有读权限，且字段
可读；`text_state` 只在首次播种时写库（写 `text_crdt` 基线），不产生 `operations`、不推进表序号。

## 广播

一次文本写成功后，按表序号广播一帧 `op_applied`：`value` 是渲染后的文本，`text_update` 是该次
写入的增量（base64）。其它在线客户端直接对本地 `Y.Doc` 应用增量，不需要用 `value` 覆盖本地状态；
只理解 `value` 的客户端仍然得到正确的显示值。

`op_applied` 的 `merge_report`（只有发起者会在首次结果里看到内容）描述本次合并：`degraded=true` 加
`degraded_reason` 加 `warnings` 表示这次写入走了降级路径（见下）。

## 降级

降级不阻断写入：文本必须先写进去，字符身份可以重建。

| `degraded_reason` | 触发 | 处理 |
|---|---|---|
| `snapshot_missing` | 单元格有文本但没有 `text_crdt` 基线 | 以 `records.data` 播种新文档；本次写入若无法放置字符，回落段落级合并 |
| `state_corrupt` | 快照或增量解码失败 | 同上 |
| `state_diverged` | 文档渲染值与 `records.data` 不一致 | 同上 |
| `baseline_unavailable` | 增量引用了服务端没有的内容（客户端停在已丢失的谱系上） | 未放置的字符留在 pending 队列；响应 `warnings` 提示用 `text_state` 重新同步 |

凡降级都写一条告警（来源 `collab.text_crdt`，级别 `warn`），带 `table_id`/`record_id`/`field_id`/`reason`，
运维据此发现「某张表的文本一直在重建」。

### 不降级的两种失败

降级只覆盖「文档读到了、但不可信」这一种情况。另外两种读不到的情况**不写**，而是报错：

| 情况 | 行为 | 理由 |
|---|---|---|
| 读不到当前值（无 `record:read`、行谓词外、记录已删、读查询失败） | 文本写入按写路径的错误码返回（`perm.denied` / `resource.not_found` / `internal.error`），`records.data` 不变 | 没有当前值就无法合并；把客户端整段文本直接覆盖上去，等于一次静默的整格覆盖，正是本节要消灭的降级 |
| 广播无法把 `text_update` 挂到对应单元格的帧上 | 帧照发（写已提交），告警 `reason=broadcast_unmatched`，并删除该单元格的 `text_crdt*`，下一次文本 op 从渲染值重新播种 | 对端只收到渲染值，必须重拉（`text_state`）；不删除文档会让两边停在两条谱系上，症状是「别人的字偶尔消失又出现」 |

非文本单元格不受第一条影响：它本来就走后写胜，不需要当前值，只读 `record:update` 的调用方仍然能写。

### `merge3` 的残余职责

`merge3`（段落级三段合并）不再是文本合并的主路径，但仍有两处用途：

1. **旧客户端 / 降级写**：`op` 帧只带 `value`（不带 `text_update`）时按段落级合并处理，行为与 M1 一致；
2. **降级兜底**：`op` 帧同时带 `text_update` 与 `value`、且文档降级时，用 `value` 做段落级合并，
   保住这次写入。

## 客户端接入

1. 建连（`/v1/collab?table_id=`）→ 收 `hello`；
2. 打开文本单元格：`text_state`（不带 `state_vector`）→ 收 `text_snapshot`，据此创建本地 `Y.Doc`；
3. 本地编辑产生 Yjs update → `op{id, record_id, field_id, base_version, text_update}`；
4. 收 `op_applied{value, text_update}`：把 `text_update` 应用进本地文档（`value` 可用于校验渲染结果）；
5. 断线重连：带本地 `state_vector` 发 `text_state`，增量或全量见上文；
6. `snapshot_required` / `snapshot`（记录级补齐）与文本补齐互不替代：前者对齐记录值，后者对齐字符历史。

服务端对同一单元格的文本 op 串行处理，客户端无需自己保证顺序；`op.id` 仍是幂等键。

## 已知限制

- 单实例：文档锁与广播都是进程内的（ADR-0002）。多实例部署时同一单元格的两个 op 必须落在同一实例，
  否则会互相覆盖；水平扩容需要把文档锁与广播换成共享实现。
- 非文本单元格写入（`op{text_update}` 打到数字字段）忽略二进制成员，仍走后写胜。
- 只对 `fieldtype.Text` 生效；其他文本类字段（电话、URL 等）暂不接入，仍走 `merge3` / 后写胜。
- 只能写、不能读某个文本字段的调用方会被拒绝（`perm.denied`）：字符合并需要服务端读当前值，而后把完整
  渲染结果回给没有字段读权限的客户端等于泄露全文。这条同时覆盖 `op{value}`：文本字段的整值写入
  也要先读当前值才能合并。
  （非文本字段不在此列：后写胜不需要当前值。）
- 没有任何后台任务会主动压缩：压缩只发生在写入路径上。
