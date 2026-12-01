# 数据进出：导入与导出

数据进出只有一条路：**异步任务 + 产物**。导入（工单 14）与导出（工单 15）都复用
`internal/platform/jobs` 的任务基座，产物统一由 `GET /v1/artifacts/{artifact_id}/content`
下载，不新增下载端点。任务状态机、租约、产物目录与过期规则见
[jobs.md](jobs.md)；本文件只写进出两侧的业务规则。

实现：`internal/io`（导入与导出）、`internal/audit/export.go`（审计异步导出）。

> 状态：导出小节（§1–§7）由工单 15 建立，导入小节（§8 起）由工单 14 补齐；两侧口径
> 各自独立，不要互相改写。

## 1. 导出端点

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/v1/tables/{table_id}/exports` | 创建导出任务，返回 `202 + Job` |
| GET | `/v1/tables/{table_id}/exports` | 本表的导出任务列表，`offset` 分页，最新在前 |
| GET | `/v1/exports/{export_id}` | 任务详情（状态、进度、`download_url`、`error`） |
| GET | `/v1/artifacts/{artifact_id}/content` | 下载产物（7 天窗口，过期 410 `artifact.expired`） |

请求体（`POST`）：

~~~json
{"format": "csv", "view_id": "01HX…", "filter": {"and": []}, "fields": ["01HX…"]}
~~~

- `format` 接受 `csv` / `json` / `xlsx`（xlsx 见 §17）。
- `view_id` 与 `filter` 互斥：同时出现 422 `validation.invalid`。
- `fields` 是显式的列选择；选了不可读字段 403 `field.forbidden`（不区分「不存在」与
  「无权限」，因此不能用来探测表结构）。
- 权限：`record:read`（`read_scope` 解析）+ 视图导出另需 `view:read`。跨租户或不存在的表
  是 404。行谓词、字段裁剪与视图 mask 全部由 `query` / `views` 的既有读路径施加。
- 任务列表与任务详情的租户口径与复核规则见 §19（导入与导出共用一套）。

## 2. 提交前就拒绝，不建任务

`POST` 在提交任务之前先**解析并探测一行**：

1. `ReadScope` 校验表可见与 `record:read`，得到可读字段集；
2. `view_id` 走 `views.Get` 校验视图可读且属于该表；
3. 用 `filter` / 视图条件取 `limit=1` 的一页，把过滤器的编译错误（未知字段、算子不支持
   、形状非法）在请求线程内变成 4xx。

因此「非法 filter / 非法 format / 不可读字段」不会留下任务行，任务列表里只有真正排队的导出。
真正的全量导出只在 worker 里发生，请求线程不做任何整表读取。

## 3. 列与行

- **列**：调用者可读字段（`policy.Description.ReadableFields`）∩ 视图可见字段 ∩ 显式
  `fields`，顺序为表的字段顺序。CSV 表头用**字段名**；JSON 对象键用**字段 id**。
- **行**：视图导出走 `views.Records`，即视图的 filter/sort/mask；筛选导出走 `query.Page`
  ，即 filter + 行谓词。两条路径都经过同一行谓词注入点，**导出不会多出一行**。
- **值**：一个单元格的**线上形态**（wire form）由 `internal/cellform` 唯一持有，
  导出侧 `ToWire`、导入侧 `FromWire` 是同一个 module 的两个方向。形态表：

  | 字段类型 | 存储形态（`records.data`） | CSV / xlsx 单元格 | JSON 值 |
  |---|---|---|---|
  | 文本 / 电话 / 超链接 | 字符串 | 字符串（公式中和见下） | 字符串 |
  | 数字 / 自动编号 | 规范十进制**字符串** | 同一个规范十进制字符串（xlsx 写数值单元格） | 字符串 |
  | 日期 / 日期时间 / 创建时间 / 更新时间 | 存储字符串 | 存储字符串（xlsx 写日期单元格 + 显示格式，§17） | 字符串 |
  | 复选框 | 布尔 | `true` / `false`（xlsx 布尔单元格） | 布尔 |
  | 单选 / 人员（单值同理） / 创建人 / 更新人 | 选项 ID / 用户 ID | 该 ID | 该 ID |
  | 多选 / 人员（多值） / 双向关联 | ID 列表 | 成员用逗号连接，由 CSV 转义整体加引号 | 数组 |
  | 关联（单值） | 目标记录 ID | 目标记录 ID（**不是** `{id,label,dangling}` 摘要） | 目标记录 ID |
  | 查找引用 | 无（读时派生） | 被查找字段的值；经双向关联时是逗号连接的多个值 | 被查找字段的值 / 数组 |
  | 无值 | 缺失 | 空串 / 空单元格 | `null` |

  说明：
  - 导出一律保留**存储形态**：读路径给 API 的 `{id,label,dangling}` 摘要属于读接口，
    导出取它的目标记录 ID（`link.StoredForm` 是读装饰的声明逆）。查找引用没有存储值，
    线上形态就是它派生出的那个值。
  - **往返可逆**：`FromWire(ToWire(x)) == x` 在格式能表达的范围内成立（表驱动用例见
    `internal/cellform` 与 `internal/io`），因此**导出的文件可以原样导回**。两处已知
    边界：查找引用列不可导入（服务端派生，导入侧不认），所以它的往返只在单元格层面成立；
    查找值本身含逗号时，文本格式无法与「多值」区分。
  - 公式中和只属于 CSV：文本类字段以 `=` `+` `-` `@` 或单引号开头时加一个单引号前缀，
    避免被表格软件当公式执行；数字字段不做前缀，以免破坏负号。前缀以「转义单引号」的方式
    保持可逆（存储值本身以单引号开头的写成两个），导入时按同样的规则剥掉一个。
- **CSV**：UTF-8 无 BOM，首行表头；RFC 4180 转义（含逗号、引号、换行）。多值单元格的成员
  用逗号连接，因此整格会被转义加引号。
- **JSON**：一个数组，每行一个对象，键为字段 id；每一列都出现在每个对象里（无值为 `null`），
  因此 JSON 与 CSV 描述同一个形状。JSON 值不参与公式中和（JSON 不是表格）。
- **xlsx**：表头是字段名并加粗；数字写数值单元格、日期写日期单元格并带格式（§17），
  其余值仍是字符串单元格（因此不需要 CSV 的公式前缀：字符串单元格不是公式）。表格的原生
  类型是文件格式的约束，不是 `cellform` 的选择：`ToWire` 在 xlsx 下给出原生 Go 值，
  由 `xlsx_write` 转成单元格。

## 4. 产物、进度与过期

- 产物由任务基座流式写入 `ARTIFACT_DIR`：一行编码一次，读一页取一页，内存只有一页记录
  与一行字节，**不整表进内存**。字节数与 SHA-256 由基座记录在 `job_artifacts`。
- 进度按**已写行数 / 总数**推进（每 500 行落一次），任务完成时置 100。总数来自首页分页。
- 分页沿用记录的键集游标：首页用 `offset=0` 拿总数，之后只用 cursor，因此十万行导出
  不会因为深 `OFFSET` 逐页变慢。
- 产物 7 天过期：维护扫描打 `deleted_at` 并删除文件，之后下载返回 410
  `artifact.expired`；`GET /v1/exports/{id}` 仍返回任务，但 `download_url` 为空。
- 任务记录 30 天清理，与产物一起级联删除。

## 5. 失败与取消

- 任务失败或取消时，worker 会删除该 attempt 产出的产物（行 + 文件），并写 `job.fail` /
  `job.cancel` 审计；半成品临时文件（`*.part`）不会留在产物目录。
- `POST /v1/jobs/{job_id}/cancel` 对**排队中**的任务立即置 cancelled；对**运行中**的任务只登记
  取消请求，由 handler 在下一个分页边界退出后才落 cancelled。导出不写业务数据，因此取消
  不需要回滚。
- 运行期错误（例如提交后调用者失去表权限）以 `error.code` 记录在任务上，导出永远不会
  「降级成导出全部」。

## 5.1 导出审计（`export.*`）

导出既走任务基座（`job.submit`/`job.succeed`/`job.fail`），也写自己的四条业务审计，
与 `job.*` 并存：任务事件回答「任务怎么样」，`export.*` 回答「导出了什么」。

| 动作 | 时机 | 摘要（白名单） |
|---|---|---|
| `export.submit` | 请求已授权且任务已创建 | `table_id`、`format`、`view_id`、`fields`（选中字段数）、`filter` |
| `export.succeed` | 产物写盘完成 | `table_id`、`format`、`rows`、`artifact_id`、`byte_size` |
| `export.fail` | worker 拒绝或失败 | `table_id`、`format`、`error`（**只记错误码**，消息可能引用单元格值） |
| `export.expire` | 产物 7 天过期被维护扫描关闭下载窗口 | `job_id`、`artifact_id`、`byte_size` |

- 资源类型是 `export`，资源 id 是任务 id；四条动作都允许无租户事件（worker 与维护扫描没有
  请求上下文）。
- 审计异步导出（§6）是审计日志的导出，因此同样写 `export.submit`/`export.succeed`/
  `export.fail`；它另有 `audit.export` 记过滤条件与产出大小。
- 时间点：`export.submit` 在提交请求内写入（任务已存在，写失败只记日志，不回滚已完成的任务
  提交）；`export.succeed`/`export.fail` 由 worker 在本次 attempt 结束时写入。

## 6. 审计异步导出

平台/租户管理员导出审计日志有两条路：同步 `GET /v1/admin/audit/export`（10 万行 / 64 MB
上限）保留，超出上限用 `POST /v1/admin/audit/exports` 提交 `audit_export` 任务，产物同样是
CSV。两者共用同一套 `audit.Filter` 与同样的行（同一排序、同样的公式中和），过滤条件在提交时
按调用者身份定型，租户管理员不能通过 body 扩大范围。细节见
[audit-alerts.md](audit-alerts.md)。

## 7. 已知边界

- `xlsx` 导出的原生类型与列宽见 §17；它只在编码层与 CSV 不同，行谓词、字段裁剪与
  产物规则完全一致。
- 导出不包含记录 id 列：列只来自字段。需要记录标识时请把主字段用于对齐。
- 大数据量导出占用一个 worker：默认单租户并发 1，租户内其他任务会排队。

## 8. 导入端点

| 方法 | 路径 | 分页 | 说明 |
|---|---|---|---|
| `POST` | `/v1/tables/{table_id}/imports` | none | multipart 上传，`202` + Job |
| `GET` | `/v1/tables/{table_id}/imports` | offset | 该表的导入任务列表 |
| `GET` | `/v1/imports/{import_id}` | none | 导入任务详情（含 `download_url`） |

上传端点不进 JSON 适配器（见 [http-layer.md](agents/http-layer.md) §2）：
`httpx.Route.Multipart(1 GiB)` 只负责协议上限，**真正的文件上限由 handler 按热配置**
`limit.import_file_bytes`（默认 50 MiB）判定。

## 9. 导入请求（multipart/form-data）

| 字段 | 类型 | 缺省 | 说明 |
|---|---|---|---|
| `file` | 文件 | 必填 | UTF-8 CSV；允许 BOM；兼容 CRLF |
| `format` | 字符串 | `csv` | `csv` 或 `xlsx`（见 §18） |
| `sheet` | 字符串 | 单工作表文件自动选择 | xlsx 的工作表名；多工作表必须指定，否则 `422 validation.sheet_required` |
| `mapping` | JSON 对象字符串 | 按字段名匹配表头 | `{"表头": "field_id"}`，也接受字段名 |
| `dry_run` | 布尔 | `false` | 只校验并产出报告，不写记录 |
| `ignore_unknown_headers` | 布尔 | `false` | 忽略映射不到字段的表头 |

`mapping` 的键是**文件里的表头文本**，值是 `field_id`（或字段名，便于把导出的文件原样导回）。
一个映射项指向文件里不存在的表头、指向不存在的字段、或两个表头映射到同一字段，都是
`422 validation.mapping_invalid`。

缺省映射（不传 `mapping`）按**字段名**匹配表头，这是「表头就是列名」的常见情形。
服务端维护的列（`created_time`/`updated_time`/`created_by`/`updated_by`/`auto_number`）
不可导入：缺省映射静默跳过它们（导出的文件天然带这些列），显式映射指向它们则 `422`。
**必填字段没有对应列**同样在请求阶段 `422`，而不是让每一行都失败一次。

单元格按字段类型转换：数字/日期/文本按原样交给字段校验器；复选框接受 `true`/`false`
（`strconv.ParseBool` 全集）；多值字段（多选、多值人员、双向关联）接受两种形态：
**JSON 数组字面量**（`["opt_a","opt_b"]`，与导出的 JSON 形态一致）和**逗号分隔**的单元格
（导出文件原样导回时的形态，空的成员被跳过）。文本类字段开头的单引号前缀（导出侧加的公式
中和）在导入时剥掉一个，因此导出文件原样导回不会把前缀写进数据。空单元格表示「没有值」：
不清空任何东西，也不满足必填。

## 10. 干跑报告

干跑用与真实写入**完全相同**的校验器逐行校验（类型、必填、唯一、关联、行谓词、字段可写性），
不写记录、不写操作日志、不推进表序号。产物 `kind=dry_run_report`，`text/csv`，列固定：

~~~csv
row,column,code,reason
2,数量,validation.invalid,must be a decimal number
~~~

- `row` 是**数据行**的一基序号（表头是第 0 行），与文件里的行号一致（引号内的换行不会错位）。
- `column` 是文件表头；整行被拒时为空（例如行谓词不匹配 `perm.row_forbidden`）。
- `code` 是真实写入会返回的错误码，`reason` 是可读原因。
- **警告行**：`code` 以 `warning.` 开头的行解释的是干跑对整份文件做的决定，而不是拒绝
  某一行。目前只有一条：`warning.duplicate_header`（`row=0`、`column` 是重复的表头）。
  派生映射遇到重复表头时**第一列生效、其余跳过**（不再静默取最后一个），警告行说明这件事；
  警告不计入 `error_count`，也不影响 `valid`。
- 干跑本身成功即 `job.status=succeeded`，`result = {dry_run:true, rows, valid, error_count, artifact_id}`；
  `error_count > 0` 不是任务失败。

## 11. 确认导入：单一事务

确认导入在**一个事务**里写完所有行（分批 INSERT，每 500 行一次检查点）：

1. 锁定表行（与所有记录写入共用同一把锁，因此序号块不会被并发写插进来）；
2. 逐行复用记录写路径：归一化 → 必填 → 数据库级字段校验（关联目标）→ 行谓词 → 唯一值 → 插入；
3. 任一行失败即整体回滚，任务 `failed`，错误信息带行号（`row 2000: …`）；
4. 取消（`POST /v1/jobs/{job_id}/cancel`）在下一个检查点中止，事务回滚，任务 `cancelled`；
5. 提交后一次性分配序号块，写入的 `operations` 全部标记 `broadcast_status=suppressed`。

因此「导入失败」永远不会留下部分行：业务数据是否写入只看行与审计，不看任务状态。

## 12. 广播：一条 `table_changed`

导入产生的操作**不逐条广播**。提交后向该表的协同订阅者发一帧（与表级恢复共用同一帧）：

~~~json
{"type":"table_changed","table_id":"…","reason":"import","records_changed":50000,
 "seq_from":1,"seq_to":100000,"actor_id":"…","at":"2026-01-01T00:00:00Z"}
~~~

客户端收到后重新拉取该表快照，并从 `seq_to` 继续。发送这一帧时**把该表的投递游标推进到
`seq_to`**：被抑制的区间由这一帧代表，所以导入之后的下一次普通写入不会因为「中间缺了
10 万条操作」被当成广播空洞（不会触发 `collab.broadcast_gap` 告警，也不会等一个 gap 周期）。

## 13. 导入上限与错误码

| 键 / 码 | HTTP | 场景 |
|---|---|---|
| `limit.import_file_bytes`（默认 50 MiB） | `413 limit.import_file_exceeded` | 上传文件超过上限 |
| `limit.import_rows`（默认 100,000） | `422 limit.import_rows_exceeded` | 数据行数超过上限 |
| `validation.mapping_invalid` | `422` | 表头/字段映射无法解析、重复映射、必填字段无列 |
| `validation.invalid` | `422` | 格式不支持、不是 multipart、文件无表头或没有数据行 |
| `perm.denied` | `403` | 无 `record:create` |
| `field.forbidden` / `perm.row_forbidden` | 干跑报告内 | 字段不可写 / 目标行在行谓词外 |

两个上限都在**请求阶段**判定，超限不产生任务、不产生写入。

## 14. 导入权限

- 上传需要目标表的 `record:create`；列表与详情需要该表的 `record:read`。
- 干跑也按行谓词与字段可写性报错（spec D8.5）：**不存在「管理员跳过校验」的路径**，
  批量写与单条写共用同一个校验器与同一个授权描述。
- `GET /v1/imports/{import_id}` 只返回调用者仍可读的表的导入任务；跨租户、非导入任务、
  表已不可读一律 `404 job.not_found`。

## 15. 导入审计

`import.submit` / `import.succeed` / `import.fail` / `import.cancel`：

- `import.submit` 记文件名、SHA-256、字节数、行数、是否干跑；
- `import.succeed` 记结果（干跑还记 `error_count` 与报告产物 id）；
- `import.fail` 只记错误码，不记消息（消息可能引用单元格值）；attempt 的**每条**失败路径都写它，
  包括干跑失败、参数不完整、暂存文件不可用等早退；
- `import.cancel` 记回滚的行数（取消时已写入又在回滚中撤销的行，不是文件总行数）。

批量写入**不写**逐条 `record.create`：一次导入 5 万行会写 5 万条审计，而记录级历史已经在
`operations` 里（可按记录、按表查，见 [records.md](records.md)）。导入的成功审计与写入在
**同一事务**内提交，所以「有行就有审计」。

## 16. 导入运维

- 上传先落到 `<ARTIFACT_DIR>/staging/<tenant>/<upload_id>.csv`；这份字节由任务终态驱动删除：
  成功/取消立即删除，**失败保留 24 小时**（`stagingTTL`）让 `retry` 重跑同一份文件，租约丢失的
  attempt 不碰它。每次上传开始时顺带清理 24 小时前的残留（进程崩溃或任务在排队时被取消的情形）。
  细节见 [jobs.md](jobs.md) §6。
- 磁盘：`staging/` 只应有进行中的导入或等待重试的失败导入；长期有文件说明清理失败，日志里有 warning。
- 想重跑一次失败导入：`POST /v1/jobs/{job_id}/retry`（新任务、沿用同一份参数），不要改库；
  暂存文件已不在（失败超过 24 小时）时返回 `409 job.not_retryable`（`details.reason = staged_file_missing`），
  需要重新上传。

## 17. xlsx 导出（工单 16）

`format=xlsx` 与 CSV/JSON 共用同一次导出：同样的行谓词、字段裁剪、视图 mask、进度、
产物与过期规则；只有编码层不同（`internal/io/xlsx_write.go`，excelize 的
`StreamWriter`）。

- **工作表**：单工作表 `数据`；首行是字段名并加粗。
- **原生类型**（这是 xlsx 的意义：文件能直接交给业务方）：

| 字段类型 | 单元格 | 数字格式 |
|---|---|---|
| number | 数值（整数写成整数，其余写成浮点） | General |
| date（`format=date`） | 日期（Excel 日期序列 + 日期格式） | `yyyy-mm-dd` |
| date（`format=datetime`）、created_time、updated_time | 日期时间 | `yyyy-mm-dd hh:mm:ss` |
| checkbox | 布尔 | — |
| 其他（text/phone/url/选项/人员/关联…） | 字符串 | — |

- 文本**不转数值**：`00123` 仍是文本 `00123`。字符串单元格不是公式，因此不需要 CSV 里
  的 `'` 前缀，导出值原样保留。
- 多值单元格（多选、多值人员、双向关联）与 CSV 一致：逗号连接的 ID 串。
- **列宽**：按表头与前 200 行内容估算（CJK 记两列），夹在 6–60 字符之间再加一格内边距。
  上限保证一列长备注不会把其它列推到屏幕外；采样窗口之后的超长值只影响显示，单元格
  内容完整。
- **内存**：行逐条交给流式 writer（工作表 XML 超过 16 MB 落临时文件），编码器只留 200 行
  采样窗口；最终 `.xlsx` 压缩包由 excelize 在内存中组装后写入产物。
- 产物 `Content-Type`：`application/vnd.openxmlformats-officedocument.spreadsheetml.sheet`。

## 18. xlsx 导入（工单 16）

`format=xlsx` 与 CSV 共用**同一套**表头映射（`mapping`）、干跑、单事务写入、行数与体积
上限、审计与 `table_changed` 广播；只有解析层不同（`internal/io/xlsx.go`，excelize 的
`Rows()` 流式读取）。

### 18.1 工作表选择

| 情形 | 结果 |
|---|---|
| 工作簿只有一个工作表 | 自动选它 |
| 多个工作表、未传 `sheet` | `422 validation.sheet_required`（`details.sheets` 列出全部名字），不产生任务 |
| `sheet` 指向不存在的工作表 | `422 validation.invalid`（`details.sheets` 列出可用名字） |
| `sheet` 指向存在的工作表 | 只读该工作表 |

### 18.2 行与单元格

- 首行是表头；表头之后的**空行整体跳过**（不占数据行号、不计入 `limit.import_rows`）。
- 一行比表头宽 → `422 validation.invalid`（带行号与原因），不静默截断。
- 单元格按**字段类型**解释，而不是按显示文本：

| 字段类型 | 单元格 | 读入 |
|---|---|---|
| date（`format=date`） | 数字且落在 1–2958465 内 | 视为 Excel 日期序列 → `YYYY-MM-DD` |
| date（`format=datetime`） | 同上 | 序列 → RFC3339 |
| date | 文本 `2024-01-02` / RFC3339 | 原样交给字段校验器 |
| number | 数字单元格 | 规范十进制（指数形式展开，文本原样） |
| checkbox | 原生布尔（`1`/`0`）或 `true`/`false` | 布尔 |
| 文本框 | 文本 | **保持文本**：`00123` 不会变成 `123` |

- 1904 日期系统的工作簿按其 `date1904` 属性换算。
- 干跑报告与 CSV **完全同格式**（`row,column,code,reason`），行号是数据行的一基序号。
- 除解析层外的一切（单事务、失败整体回滚、`suppressed` 操作、一条 `table_changed`）与
  §9–§12 相同，不再重复。

## 19. 任务列表与详情的租户口径（20）

导入与导出的两条任务列表、两条任务详情共用一套口径，孪生端点不再各写一份：

- **列表**：先 `ReadScope(table_id)` 解析表可读性，再用 `scope.Sub.TenantID`（表所属
  租户）过滤任务行，**不是**调用者的活动租户（`reqctx.TenantID`）。平台管理员没有
  活动租户；若按调用者租户过滤，对一张本可读的表的任务列表会静默返回
  `200 items: []`，把「没导出过」与「查错租户」混为一谈。表不可读或跨租户仍是 404
  （`resource.not_found`）。
- **详情**：`GET /v1/exports/{export_id}` 与 `GET /v1/imports/{import_id}` 读出任务后
  **复核**该任务所属表的 `ReadScope`。提交时的授权不覆盖后续读取：权限撤销后详情
  立即 404。未知 id、跨租户、任务类型不符与表已不可读一律 `404 job.not_found`
  （同一答案，不做存在性预言）。
- **为什么平台管理员用例不端到端构造**：平台管理员的访问令牌没有租户，而
  `records.ReadScope` 的 `tableForRead` 按 subject 租户查表，因此平台管理员在当前
  records 口径下解析不出任何表（与任务端点无关）。列表的租户来源因此由
  `io.Deps` 的 `ReadScope` 接缝验证：注入一个报告「表租户」的读作用域、请求上下
  文租户为空，断言两条列表都按表租户取任务。
