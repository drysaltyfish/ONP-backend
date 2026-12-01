# 数据进出：导入与导出

数据进出只有一条路：**异步任务 + 产物**。导入（工单 14）与导出（工单 15）都复用
`internal/platform/jobs` 的任务基座，产物统一由 `GET /v1/artifacts/{artifact_id}/content`
下载，不新增下载端点。任务状态机、租约、产物目录与过期规则见
[jobs.md](jobs.md)；本文件只写进出两侧的业务规则。

实现：`internal/io`（导出）、`internal/audit/export.go`（审计异步导出）。

> 状态：本文档随工单 15 建立，导出部分已实现；导入部分由工单 14 补齐（multipart、
> 干跑报告、单事务写入），补充时不要改动导出小节的口径。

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

- `format` 只接受 `csv` / `json`；`xlsx` 属工单 16。
- `view_id` 与 `filter` 互斥：同时出现 422 `validation.invalid`。
- `fields` 是显式的列选择；选了不可读字段 403 `field.forbidden`（不区分「不存在」与
  「无权限」，因此不能用来探测表结构）。
- 权限：`record:read`（`read_scope` 解析）+ 视图导出另需 `view:read`。跨租户或不存在的表
  是 404。行谓词、字段裁剪与视图 mask 全部由 `query` / `views` 的既有读路径施加。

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
- **值**：导出保留**存储形态**。link 单元格是目标记录 ID（不是读路径的 `{id,label,dangling}`
  摘要），user 是用户 ID，单选/多选是选项 ID，数字是规范十进制文本，日期是存储字符串。
  多值单元格（多选/多值人员）在 CSV 里以逗号分隔并整体加引号，在 JSON 里是数组。
  缺失值为 CSV 空串 / JSON `null`。
- **CSV**：UTF-8 无 BOM，首行表头；RFC 4180 转义（含逗号、引号、换行）。文本类字段（text/phone/url）以 `=` `+` `-`
  `` 开头时加单引号前缀，避免被表格软件当公式执行；数字字段不做此前缀，以免破坏负号。
- **JSON**：一个数组，每行一个对象，键为字段 id；每一列都出现在每个对象里（无值为 `null`），
  因此 JSON 与 CSV 描述同一个形状。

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

## 6. 审计异步导出

平台/租户管理员导出审计日志有两条路：同步 `GET /v1/admin/audit/export`（10 万行 / 64 MB
上限）保留，超出上限用 `POST /v1/admin/audit/exports` 提交 `audit_export` 任务，产物同样是
CSV。两者共用同一套 `audit.Filter` 与同样的行（同一排序、同样的公式中和），过滤条件在提交时
按调用者身份定型，租户管理员不能通过 body 扩大范围。细节见
[audit-alerts.md](audit-alerts.md)。

## 7. 已知边界

- `xlsx` 导出（原生数字/日期类型、列宽）属工单 16；本票对 `xlsx` 返回 422。
- 导出不包含记录 id 列：列只来自字段。需要记录标识时请把主字段用于对齐。
- 大数据量导出占用一个 worker：默认单租户并发 1，租户内其他任务会排队。
