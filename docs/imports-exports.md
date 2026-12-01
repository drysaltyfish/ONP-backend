# 数据进出：导入与导出

数据进出只有一条路：**异步任务（`jobs`）+ 产物（`job_artifacts`）**。导入整次单事务，
失败或取消整体回滚；导出按视图或筛选生成产物，7 天内可下载。任务基座本身见
[`docs/jobs.md`](jobs.md)，本文只写导入/导出切片自己的规则。

> 本文件由导入工单（14）建立；导出工单（15）在同一文件追加导出章节。

## 1. 端点

| 方法 | 路径 | 分页 | 说明 |
|---|---|---|---|
| `POST` | `/v1/tables/{table_id}/imports` | none | multipart 上传，`202` + Job |
| `GET` | `/v1/tables/{table_id}/imports` | offset | 该表的导入任务列表 |
| `GET` | `/v1/imports/{import_id}` | none | 导入任务详情（含 `download_url`） |

上传端点不进 JSON 适配器（见 [`docs/agents/http-layer.md`](agents/http-layer.md) §2）：
`httpx.Route.Multipart(1 GiB)` 只负责协议上限，**真正的文件上限由 handler 按热配置**
`limit.import_file_bytes`（默认 50 MiB）判定。

## 2. 请求（multipart/form-data）

| 字段 | 类型 | 缺省 | 说明 |
|---|---|---|---|
| `file` | 文件 | 必填 | UTF-8 CSV；允许 BOM；兼容 CRLF |
| `format` | 字符串 | `csv` | 本里程碑只有 `csv`；`xlsx` 由 xlsx 工单加入 |
| `mapping` | JSON 对象字符串 | 按字段名匹配表头 | `{"表头": "field_id"}`，也接受字段名 |
| `dry_run` | 布尔 | `false` | 只校验并产出报告，不写记录 |
| `ignore_unknown_headers` | 布尔 | `false` | 忽略映射不到字段的表头 |

`mapping` 的键是**文件里的表头文本**，值是 `field_id`（或字段名，便于把导出的文件原样导回）。
一个映射项指向文件里不存在的表头、指向不存在的字段、或两个表头映射到同一字段，都是 `422 validation.mapping_invalid`。

缺省映射（不传 `mapping`）按**字段名**匹配表头，这是「表头就是列名」的常见情形。
服务端维护的列（`created_time`/`updated_time`/`created_by`/`updated_by`/`auto_number`）不可导入：
缺省映射静默跳过它们（导出的文件天然带这些列），显式映射指向它们则 `422`。
**必填字段没有对应列**同样在请求阶段 `422`，而不是让每一行都失败一次。

## 3. 干跑报告

干跑用与真实写入**完全相同**的校验器逐行校验（类型、必填、唯一、关联、行谓词、字段可写性），
不写记录、不写操作日志、不推进表序号。产物 `kind=dry_run_report`，`text/csv`，列固定：

```csv
row,column,code,reason
2,数量,validation.invalid,must be a decimal number
```

- `row` 是**数据行**的一基序号（表头是第 0 行），与文件里的行号一致（引号内的换行不会错位）。
- `column` 是文件表头；整行被拒时为空（例如行谓词不匹配 `perm.row_forbidden`）。
- `code` 是真实写入会返回的错误码，`reason` 是可读原因。
- 干跑本身成功即 `job.status=succeeded`，`result = {dry_run:true, rows, valid, error_count, artifact_id}`；
  `error_count > 0` 不是任务失败。

## 4. 确认导入：单一事务

确认导入在**一个事务**里写完所有行（分批 INSERT，每 500 行一次检查点）：

1. 锁定表行（与所有记录写入共用同一把锁，因此序号块不会被并发写插进来）；
2. 逐行复用记录写路径：归一化 → 必填 → 数据库级字段校验（关联目标）→ 行谓词 → 唯一值 → 插入；
3. 任一行失败即整体回滚，任务 `failed`，错误信息带行号（`row 2000: …`）；
4. 取消（`POST /v1/jobs/{job_id}/cancel`）在下一个检查点中止，事务回滚，任务 `cancelled`；
5. 提交后一次性分配序号块，写入的 `operations` 全部标记 `broadcast_status=suppressed`。

因此「导入失败」永远不会留下部分行：业务数据是否写入只看行与审计，不看任务状态。

## 5. 广播：一条 `table_changed`

导入产生的操作**不逐条广播**。提交后向该表的协同订阅者发一帧：

```json
{"type":"table_changed","table_id":"…","reason":"import","records_changed":50000,
 "seq_from":1,"seq_to":100000,"actor_id":"…","at":"2026-01-01T00:00:00Z"}
```

客户端收到后重新拉取该表快照，并从 `seq_to` 继续。序列游标因此**跳过**被抑制的区间：
订阅者不会因为「缺了 10 万条操作」而收到广播空洞告警。该帧与表级恢复（08）共用，`reason` 区分来源。

## 6. 上限与错误码

| 键 / 码 | HTTP | 场景 |
|---|---|---|
| `limit.import_file_bytes`（默认 50 MiB） | `413 limit.import_file_exceeded` | 上传文件超过上限 |
| `limit.import_rows`（默认 100,000） | `422 limit.import_rows_exceeded` | 数据行数超过上限 |
| `validation.mapping_invalid` | `422` | 表头/字段映射无法解析、重复映射、必填字段无列 |
| `validation.invalid` | `422` | 格式不支持、不是 multipart、文件无表头 |
| `perm.denied` | `403` | 无 `record:create` |
| `field.forbidden` / `perm.row_forbidden` | 干跑报告内 | 字段不可写 / 目标行在行谓词外 |

两个上限都在**请求阶段**判定，超限不产生任务、不产生写入。

## 7. 权限

- 上传需要目标表的 `record:create`；列表与详情需要该表的 `record:read`。
- 干跑也按行谓词与字段可写性报错（spec D8.5）：**不存在「管理员跳过校验」的路径**，
  批量写与单条写共用同一个校验器与同一个授权描述。
- `GET /v1/imports/{import_id}` 只返回调用者仍可读的表的导入任务；跨租户、非导入任务、
  表已不可读一律 `404 job.not_found`。

## 8. 审计

`import.submit` / `import.succeed` / `import.fail` / `import.cancel`：

- `import.submit` 记文件名、SHA-256、字节数、行数、是否干跑；
- `import.succeed` 记结果（干跑还记 `error_count` 与报告产物 id）；
- `import.fail` 只记错误码，不记消息（消息可能引用单元格值）；
- `import.cancel` 记回滚的行数。

批量写入**不写**逐条 `record.create`：一次导入 5 万行会写 5 万条审计，而记录级历史已经在
`operations` 里（可按记录、按表查，见 [`docs/history.md`](history.md)）。导入的成功审计与
写入在**同一事务**内提交，所以「有行就有审计」。

## 9. 运维

- 上传先落到 `<ARTIFACT_DIR>/staging/<tenant>/<upload_id>.csv`，任务结束后（成功/失败/取消）立即删除；
  每次上传开始时顺带清理 24 小时前的残留（进程崩溃或任务在排队时被取消的情形）。
- 磁盘：`staging/` 只应有进行中的导入；长期有文件说明清理失败，日志里有 warn。
- 想重跑一次失败导入：`POST /v1/jobs/{job_id}/retry`（新任务、沿用同一份参数），不要改库。
