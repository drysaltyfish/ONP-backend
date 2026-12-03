# M2 验收记录

本文件记录 M2「呈现与协作」在 `m2-integration` 分支上的实现与验证结果，供部署、演示与后续里程碑对照。M1 的验收记录见 [m1-acceptance.md](m1-acceptance.md)。

## 范围

工单 01–18 全部落地，四个波次：

| 波次 | 工单 | 主题 |
|---|---|---|
| W1 基座 | 01–05 | 异步任务与产物、关系边表与双向关联、聚合编译、历史与保留、字符级 CRDT |
| W2 呈现与协作 | 06–12 | 五种视图与分组取数、评论、历史恢复、查找引用、视图共享与视图级权限、表单配置、视图配置协同 |
| W3 收口 | 13–15 | @提及与通知、CSV 导入、导出与异步审计导出 |
| W4 终局 | 16–18 | xlsx 导入导出、全表搜索、端到端验收与文档收尾 |

完成判据（`FEATURES.md` §4）：一份数据多视图呈现且筛选互不干扰；评论与历史可追溯到人；Excel 可导入导出。三项均由下文的端到端用例与演示脚本覆盖。

## 运行环境

- Go 1.25（`go.mod` 的指令要求；CI 与 Dockerfile 已对齐）
- PostgreSQL 16（生产通过 `DATABASE_URL`；测试用 embedded-postgres，不依赖外部实例）
- 本机：Windows 11 + Intel Core Ultra X7 358H，SQLite/embedded PostgreSQL 16，`go test` 单进程顺序执行
- 配置入口 `.env.example`；单机启动 `docker compose up -d`
- 本机无 `make`/`python3`：本文命令一律用 `py` 与裸 `go`；`make milestone-check` 在能跑 make 的环境执行

## 测试证据

以下输出来自 `m2/18-acceptance` 分支（`m2-integration` + 本票改动）的一次完整实跑。

### 门禁

| 命令 | 结果 |
|---|---|
| `gofmt -l .` | 无输出 |
| `go vet ./...` | 通过（无输出） |
| `go build ./...` | 通过 |
| `go test ./... -count=1 -timeout 40m` | **全部通过**：33 个包中 30 个有测试且 `ok`，3 个无测试文件（`cmd/onp`、`internal/platform/reqctx`、`scripts/harnessmetrics`），0 失败；最慢的两个包是 `internal/io`（200.5 s）与 `internal/link`（189.8 s），整轮门禁（含 gofmt/vet/build/openapi/conventions/harness 与全量测试）墙钟约 3 分 50 秒 |
| `py scripts/validate_openapi.py` | 通过：`paths=115 operations=168 schemas=46 refs=423` |
| `py scripts/check_conventions.py` | 通过（含 `docs-required`、`readme-length`、`readme-sections`、`docs-links`、`file-length` 等全部检查） |
| `go test ./internal/app -run 'TestRoutes' -count=1` | 通过（路由表与 openapi 差集为零） |
| `go run ./scripts/harnessmetrics` | `support=116,391 B`（基线 153,600 B）、`construction sites=30`（基线 30）、`duplicates=0` → OK |

### 契约

- openapi 中 `x-reason: M2` 残留数 = **0**（`grep -c 'x-reason: M2' docs/api/openapi.yaml`）；M2 的 19 个占位 operation 已全部翻转为 `x-milestone: true`，新增 operation 与 §6.1 一致。
- 每个列表 operation 的 `x-pagination` 与 FEATURES.md §5.4 一致：新增的 imports/exports/jobs/notifications/comments/表级 history 为 `offset`，`records:search` 与 `records:aggregate` 为 `none`，分组视图取数只允许 offset（带 cursor 返回 422）。
- 非 JSON 端点白名单**五行**（全量口径以 [agents/http-layer.md](agents/http-layer.md) §2 为准）：`POST /v1/tables/{table_id}/imports`（multipart 上传）与 `GET /v1/artifacts/{artifact_id}/content`（流式下载）是请求/响应体口径上的两个；另有 `GET /v1/admin/audit/export`（流式 CSV）、`GET /v1/collab`（WebSocket 升级）与 `GET /healthz`、`GET /readyz`（纯文本探针），各自跳过 JSON 适配器的理由不同，逐个理由见该表与 [api/routes.md](api/routes.md)。

### harness 重冻结

M2 的十八张工单把共享 harness 从「M1 fixtures」扩成「M1 + M2 fixtures」。spec D11 一次性授权到 support 160,000 B / 51 个构造点；收尾按实测重新冻结（只降不升）：

| 指标 | 实测 | 重冻结基线 |
|---|---|---|
| support | 116,391 B | 153,600 B（口径变更，基线不随之下调） |
| construction seams | 30（0 处未标注） | 30 |

口径在 refactor-07 票 29 变更（按跨测试文件引用度量）；门禁不能靠改口径变松，所以基线仍保留 M2 收尾的 153,600 B，只降不升。
详见 [agents/test-harness.md](agents/test-harness.md) §7。

## 端到端用例

九条用例全部在 `internal/app` 内、走 `testutil.NewStack` 装配的真栈（真实中间件链、真实路由、真实 PostgreSQL），用**真实会话令牌**（`POST /v1/auth/login`）而不是测试旁路：

| 用例 | 覆盖的 §9.1 步骤 |
|---|---|
| `TestM2Step1FiveViewTypes` | 1：建应用/表/字段，建五种视图，非法类型与非法分组被拒 |
| `TestM2Step2ViewsFilterIndependentlyAndGroupLikeTheAggregate` | 2：两个视图各自筛选互不影响；分组视图 `groups` 与聚合口径一致；分组 + cursor 422 |
| `TestM2Step3CollaborativeTextConverges` | 3：两个客户端改动同一文本单元格的不同位置、两端收敛不丢字；断线后带状态向量补齐 |
| `TestM2Step4CommentsMentionsAndNotifications` | 4：评论 + @提及 → 被提及者可读则收到一条未读并可标记已读；不可读者无通知；行谓词外的评论 404 |
| `TestM2Step5HistoryAndRestore` | 5：一次改 3 个字段 → 3 条旧值→新值；记录恢复到改前并生成新 version；表级恢复走异步任务；超保留窗口 422 |
| `TestM2Step6CsvDryRunImportAndXlsxExport` | 6：3 行 CSV 干跑（1 行类型错误）报告行号/列/原因且不写数据；修正后单事务导入；xlsx 导出保留数字与日期原生类型、表头加粗 |
| `TestM2Step7RelationsAndLookup` | 7：双向关联 A→B 后 B 出现反向字段并可见反向记录；lookup 取到对端字段；按 lookup 筛选成功、排序 422、聚合 422、二跳 422、只读单元格 422；删正向字段联动删反向 |
| `TestM2Step8SearchAndAggregate` | 8：「网协维枢」命中并带高亮片段；「怎么申请报销」不归零；二维分组 + count/sum 与手工统计一致；空查询 422 |
| `TestM2Step9JobLifecycleAndArtifactRetention` | 任务与产物运维面（§9.1 第 40 条）：终态任务不可取消/重试（409）、未知任务/产物 404、排队任务可取消、产物过期 410 `artifact.expired` |

辅助断言（每条用例内）：审计行（`comment.create`、`notification.read`、`history.restore`、`import.submit`、`import.succeed`）、错误码（`validation.*`、`field.readonly`、`job.not_*`、`artifact.*`、`pagination.cursor_unsupported`）与最终数据状态（`records.data`、任务状态、产物内容）。

运行方式：

```bash
go test ./internal/app -run 'TestM2Step' -count=1 -v
```

## 里程碑演示脚本

以下是**可复制执行**的 curl 序列，覆盖 §9.1 的八个步骤。约定：

- `BASE` 与服务启动方式见 [部署文档](deployment.md)；`TOKEN` 是租户管理员（或平台管理员）的 access token；
- 解析用 `jq`（没有 jq 时用任意 JSON 工具取同名字段）；
- 导入是 multipart，导出与任务查询是 JSON；产物下载是流式响应。

```bash
BASE=http://127.0.0.1:8080
TOKEN=$(curl -s -X POST $BASE/v1/auth/login -H 'content-type: application/json' \
  -d '{"username":"admin","password":"<BOOTSTRAP_ADMIN_PASSWORD>"}' | jq -r .access_token)
api() { curl -s -H "authorization: Bearer $TOKEN" -H 'content-type: application/json' "$@"; }
```

### 步骤 1：应用、表、字段与五种视图

```bash
APP=$(api -X POST $BASE/v1/apps -d '{"name":"M2 验收应用"}' | jq -r .id)

# 文本 + 单选 + 日期（起止两个）+ 数字
TABLE=$(api -X POST $BASE/v1/apps/$APP/tables -d '{
  "name":"任务","fields":[
    {"name":"阶段","type":"single_select","options":[
      {"id":"opt-todo","name":"待办"},{"id":"opt-doing","name":"进行中"},{"id":"opt-done","name":"已完成"}]},
    {"name":"开始日期","type":"date"},
    {"name":"结束日期","type":"date"},
    {"name":"工作量","type":"number"}]}' | jq -r .id)

FIELDS=$(api $BASE/v1/tables/$TABLE/fields)
TITLE=$(echo "$FIELDS" | jq -r '.items[]|select(.is_primary)|.id')
STAGE=$(echo "$FIELDS" | jq -r '.items[]|select(.name=="阶段")|.id')
START=$(echo "$FIELDS" | jq -r '.items[]|select(.name=="开始日期")|.id')
END=$(echo "$FIELDS"   | jq -r '.items[]|select(.name=="结束日期")|.id')
AMOUNT=$(echo "$FIELDS"| jq -r '.items[]|select(.name=="工作量")|.id')

# 表格视图由建表自动创建；其余四种显式建
api -X POST $BASE/v1/tables/$TABLE/views -d '{"name":"看板","type":"kanban","config":{"group":["'$STAGE'"]}}'
api -X POST $BASE/v1/tables/$TABLE/views -d '{"name":"日历","type":"calendar","config":{"date_field":"'$START'"}}'
api -X POST $BASE/v1/tables/$TABLE/views -d '{"name":"甘特","type":"gantt","config":{"start_field":"'$START'","end_field":"'$END'"}}'
api -X POST $BASE/v1/tables/$TABLE/views -d '{"name":"表单","type":"form","config":{"form":{"title":"任务登记","fields":[{"field_id":"'$TITLE'","required":true}]}}}'

# 非白名单类型：422 validation.view_type_unsupported
api -X POST $BASE/v1/tables/$TABLE/views -d '{"name":"画册","type":"gallery"}'
```

### 步骤 2：两个视图各自筛选，分组与聚合同口径

```bash
for row in '任务A|opt-todo|2025-01-01|2025-01-05|10' '任务B|opt-doing|2025-01-06|2025-01-10|20' \
           '任务C|opt-done|2025-01-11|2025-01-15|30' '任务D|opt-todo|2025-01-16|2025-01-20|40'; do
  IFS='|' read -r name stage s e amount <<< "$row"
  api -X POST $BASE/v1/tables/$TABLE/records -d "{\"data\":{\"$TITLE\":\"$name\",\"$STAGE\":\"$stage\",\"$START\":\"$s\",\"$END\":\"$e\",\"$AMOUNT\":\"$amount\"}}" > /dev/null
done

PENDING=$(api -X POST $BASE/v1/tables/$TABLE/views -d '{"name":"待办","type":"grid","config":{"filter":{"and":[{"field":"'$STAGE'","op":"eq","value":"opt-todo"}]}}}' | jq -r .id)
BUSY=$(api -X POST $BASE/v1/tables/$TABLE/views -d '{"name":"高工作量","type":"grid","config":{"filter":{"and":[{"field":"'$AMOUNT'","op":"gt","value":25}]}}}' | jq -r .id)

api $BASE/v1/views/$PENDING/records | jq '.total, [.items[].data["'$TITLE'"]]'   # 2，任务A/任务D
api $BASE/v1/views/$BUSY/records    | jq '.total, [.items[].data["'$TITLE'"]]'   # 2，任务C/任务D
api $BASE/v1/views/$PENDING/records | jq '.total'                                # 仍是 2：筛选互不干扰

GROUPED=$(api -X POST $BASE/v1/tables/$TABLE/views -d '{"name":"按阶段分组","type":"kanban","config":{"group":["'$STAGE'"]}}' | jq -r .id)
api $BASE/v1/views/$GROUPED/records | jq '.groups'

# 同一维度的聚合必须给出同样的数字
api -X POST $BASE/v1/tables/$TABLE/records:aggregate \
  -d '{"group_by":["'$STAGE'"],"metrics":[{"fn":"count"}]}' | jq '.buckets'

# 分组视图是 offset 页：带游标 422 pagination.cursor_unsupported
api "$BASE/v1/views/$GROUPED/records?cursor=v1.x"
```

### 步骤 3：两个客户端同改一个文本单元格

WebSocket 客户端先握手 `GET /v1/collab?table_id=<TABLE>&access_token=<TOKEN>`，收 `hello` 后按
[协同协议](api/collab-protocol.md) 发帧。最小序列（前端用 `yjs` 时等价于 `Y.applyUpdate`）：

```jsonc
// A、B 两个客户端各自打开同一单元格：不带状态向量 → 收全量快照
{"type":"text_state","record_id":"<RECORD>","field_id":"<TITLE>"}
// ← {"type":"text_snapshot","update":"<base64 V1 update>"}

// A 在头部插入、B 在尾部追加（各自的 update 由本地 Y.Doc 生成）
{"type":"op","id":"a-1","record_id":"<RECORD>","field_id":"<TITLE>","base_version":1,"text_update":"<base64>"}
{"type":"op","id":"b-1","record_id":"<RECORD>","field_id":"<TITLE>","base_version":1,"text_update":"<base64>"}
// ← 两个客户端都收到 {"type":"op_applied","value":"...","text_update":"<base64>"}，应用后文本一致

// B 断线重连：带上它离开时的状态向量 → 只补差量
{"type":"text_state","record_id":"<RECORD>","field_id":"<TITLE>","state_vector":"<base64>"}
// ← {"type":"text_update","update":"<base64>"}
```

服务端把渲染文本写回 `records.data`，因此普通 REST 读能立即看到同样的文本：

```bash
api $BASE/v1/tables/$TABLE/records/<RECORD> | jq '.data["'$TITLE'"]'
```

### 步骤 4：评论、@提及与通知

```bash
RECORD=$(api -X POST $BASE/v1/tables/$TABLE/records -d '{"data":{"'$TITLE'":"被讨论的任务"}}' | jq -r .id)

# 建一个可读本表的成员（需要租户管理员令牌）
MEMBER=$(api -X POST $BASE/v1/users -d '{"username":"member","email":"member@example.test","password":"<密码>"}' | jq -r .id)
ROLE=$(api -X POST $BASE/v1/apps/$APP/roles \
  -d '{"name":"reader","permissions":{"table":["read","comment:create"],"record":["read"]}}' | jq -r .id)
api -X POST $BASE/v1/apps/$APP/role-bindings \
  -d '{"role_id":"'$ROLE'","principal_type":"user","principal_id":"'$MEMBER'","resource_type":"table","resource_id":"'$TABLE'"}'

COMMENT=$(api -X POST $BASE/v1/records/$RECORD/comments \
  -d '{"body":"@member 请确认这条任务","mentions":["'$MEMBER'"]}' | jq -r .id)

# 被提及者登录后：一条未读通知
curl -s -H "authorization: Bearer $MEMBER_TOKEN" "$BASE/v1/notifications?unread_only=true" | jq '.total, .items[0].kind'
# → 1，"mention"
curl -s -X POST -H "authorization: Bearer $MEMBER_TOKEN" -H 'content-type: application/json' \
  "$BASE/v1/notifications:read" -d '{"ids":["<NOTIFICATION_ID>"]}'

# 无读权限的账号被 @ 时不产生通知（正文保留为普通文本）
```

### 步骤 5：历史与恢复

```bash
# 先记下当前最大序号：它是"改之前"的恢复目标
TARGET=$(api "$BASE/v1/tables/$TABLE/history?limit=1" | jq -r '.items[0].seq')

VERSION=$(api $BASE/v1/tables/$TABLE/records/$RECORD | jq .version)
api -X PATCH $BASE/v1/tables/$TABLE/records/$RECORD \
  -d '{"data":{"'$TITLE'":"改名","'$AMOUNT'":"99"},"version":'$VERSION'}' > /dev/null

# 逐条历史：谁、何时、旧值 → 新值
api $BASE/v1/records/$RECORD/history | jq '.items[] | {seq, field_id, before, after, actor_id, request_id}'

# 记录级恢复（同步）：回到改前，并生成新的 version
api -X POST $BASE/v1/records/$RECORD/history:restore -d '{"to_seq":'$TARGET'}' | jq '.version, .data'

# 表级恢复（异步）：202 + job
api -X POST $BASE/v1/tables/$TABLE/history:restore -d '{"to_seq":'$TARGET'}' | jq '.id, .status'
api $BASE/v1/jobs/<JOB_ID> | jq '.status'

# 超出保留窗口：422 validation.history_unavailable
api -X POST $BASE/v1/records/$RECORD/history:restore -d '{"to_time":"2000-01-01T00:00:00Z"}'
```

### 步骤 6：CSV 干跑 → 导入 → xlsx 导出

```bash
# 3 行，其中 1 行工作量不是数字
printf '标题,工作量,开始日期\n任务甲,1,2025-01-02\n任务乙,不是数字,2025-01-03\n任务丙,3,2025-01-04\n' > tasks.csv

DRY=$(curl -s -X POST $BASE/v1/tables/$TABLE/imports -H "authorization: Bearer $TOKEN" \
  -F 'file=@tasks.csv' -F 'format=csv' -F 'dry_run=true' | jq -r .id)
curl -s -H "authorization: Bearer $TOKEN" $BASE/v1/jobs/$DRY | jq '.result'      # rows=3, error_count=1
REPORT=$(curl -s -H "authorization: Bearer $TOKEN" $BASE/v1/jobs/$DRY | jq -r .download_url)
curl -s -H "authorization: Bearer $TOKEN" "$BASE$REPORT"
# → 报告 CSV：row=2，column=工作量，code=validation.invalid

# 修正后确认导入（整次单事务）；任务成功即数据已写入
printf '标题,工作量,开始日期\n任务甲,1,2025-01-02\n任务乙,2,2025-01-03\n任务丙,3,2025-01-04\n' > tasks.csv
IMPORT=$(curl -s -X POST $BASE/v1/tables/$TABLE/imports -H "authorization: Bearer $TOKEN" \
  -F 'file=@tasks.csv' -F 'format=csv' | jq -r .id)
curl -s -H "authorization: Bearer $TOKEN" $BASE/v1/jobs/$IMPORT | jq '.status'   # "succeeded"

# 导出 xlsx：数字与日期保留原生类型，列宽可用
EXPORT=$(api -X POST $BASE/v1/tables/$TABLE/exports -d '{"format":"xlsx"}' | jq -r .id)
URL=$(curl -s -H "authorization: Bearer $TOKEN" $BASE/v1/jobs/$EXPORT | jq -r .download_url)
curl -s -H "authorization: Bearer $TOKEN" "$BASE$URL" -o tasks.xlsx && file tasks.xlsx
```

### 步骤 7：双向关联与查找引用

```bash
CUSTOMERS=$(api -X POST $BASE/v1/apps/$APP/tables -d '{"name":"客户","fields":[{"name":"等级","type":"text"}]}' | jq -r .id)
CFIELDS=$(api $BASE/v1/tables/$CUSTOMERS/fields)
CLEVEL=$(echo "$CFIELDS" | jq -r '.items[]|select(.name=="等级")|.id')
CTITLE=$(echo "$CFIELDS" | jq -r '.items[]|select(.is_primary)|.id')
ALPHA=$(api -X POST $BASE/v1/tables/$CUSTOMERS/records -d '{"data":{"'$CTITLE'":"客户甲","'$CLEVEL'":"重点"}}' | jq -r .id)

# 双向关联：对端表自动出现反向字段
RELATION=$(api -X POST $BASE/v1/tables/$TABLE/fields \
  -d '{"name":"关联客户","type":"duplex_link","property":{"target_table_id":"'$CUSTOMERS'"}}' | jq -r .id)
api $BASE/v1/tables/$CUSTOMERS/fields | jq '.items[] | select(.property.symmetry_of=="'$RELATION'") | {id,name,type}'

VERSION=$(api $BASE/v1/tables/$TABLE/records/$RECORD | jq .version)
api -X PATCH $BASE/v1/tables/$TABLE/records/$RECORD \
  -d '{"data":{"'$RELATION'":["'$ALPHA'"]},"version":'$VERSION'}' > /dev/null
api $BASE/v1/tables/$CUSTOMERS/records/$ALPHA | jq '.data'    # 反向字段里能看到这条任务

# 查找引用：单跳、只读、可筛选、不可排序
LOOKUP=$(api -X POST $BASE/v1/tables/$TABLE/fields \
  -d '{"name":"客户等级","type":"lookup","property":{"link_field_id":"'$RELATION'","target_field_id":"'$CLEVEL'"}}' | jq -r .id)
api $BASE/v1/tables/$TABLE/records/$RECORD | jq '.data["'$LOOKUP'"]'   # [{"id":..,"value":"重点","dangling":false}]

api -X POST $BASE/v1/tables/$TABLE/records:query \
  -d '{"filter":{"and":[{"field":"'$LOOKUP'","op":"eq","value":"重点"}]}}' | jq '.total'   # 1

api -X POST $BASE/v1/tables/$TABLE/records:query \
  -d '{"sort":[{"field":"'$LOOKUP'","direction":"asc"}]}'        # 422 validation.sort_not_supported
api -X POST $BASE/v1/tables/$TABLE/records:aggregate \
  -d '{"group_by":["'$LOOKUP'"],"metrics":[{"fn":"count"}]}'      # 422 validation.aggregate_not_supported
```

### 步骤 8：搜索与聚合

```bash
# 专有名词：整词命中，带高亮片段
api "$BASE/v1/tables/$TABLE/records:search?q=网协维枢" | jq '{total:(.items|length), highlights}'

# 疑问句不归零（停用词/疑问词在 Go 侧过滤）
api "$BASE/v1/tables/$TABLE/records:search?q=怎么申请报销" | jq '[.items[].data["'$TITLE'"]]'

# 二维分组 + count/sum，与手工统计一致
api -X POST $BASE/v1/tables/$TABLE/records:aggregate \
  -d '{"group_by":["'$STAGE'","'$START'"],"metrics":[{"fn":"count"},{"field":"'$AMOUNT'","fn":"sum"}]}' \
  | jq '.buckets, .truncated'

# 空查询：422 validation.search_query_empty
api "$BASE/v1/tables/$TABLE/records:search?q="
```

## 性能

命令与目标见 spec §7.3；下列数字是本机（Windows、单实例、embedded PostgreSQL）的实测值，结论以 CI 的安静环境为准。
墙钟门限的用例由 `ONP_PERF=1` 打开。

```bash
ONP_PERF=1 go test ./internal/query -run 'P95' -count=1 -v
ONP_PERF=1 go test ./internal/search -run 'TestSearch100kP95' -count=1 -v
go test ./internal/records -run '^$' -bench 'BenchmarkRecordCreate|BenchmarkRecordUpdateWithBroadcast' -benchtime 3x
go test ./internal/collab  -run '^$' -bench 'BenchmarkCollabBroadcast' -benchtime 3x
go test ./internal/io -run 'TestFiftyThousandRowsImportCompletely' -count=1 -v
# 收口补齐的三条 §7.3 基准（19 号票），-benchtime=1x 的单次实测
go test ./internal/io     -run '^$' -bench BenchmarkImport50k -benchtime=1x
go test ./internal/crdt   -run '^$' -bench BenchmarkCRDTMerge -benchtime=1x
go test ./internal/views  -run '^$' -bench BenchmarkViewGrouped100k -benchtime=1x
```

| 场景 | 实测 | 目标 |
|---|---|---|
| 10 万行列表查询 p95 | 14.38 ms | ≤ 200 ms（M1 基线） |
| 10 万行嵌套筛选 p95 | 17.96 ms | ≤ 200 ms（M1 基线） |
| 游标翻页 p95 | 1.57 ms | — |
| 10 万行二维聚合 p95 | 293.40 ms | ≤ 400 ms（M2 §7.3） |
| 10 万行单关键词搜索 p95 | 8.05 ms | ≤ 150 ms（M2 §7.3） |
| 创建记录（含广播，HTTP 全路径） | 5.50 ms/op | ≤ 100 ms |
| 更新记录含广播 | 2.23 ms/op | ≤ 100 ms |
| 协同扇出广播 | 4.90 µs/op | 端到端可见 ≤ 150 ms |
| 5 万行 CSV 导入（单事务） | 23.78 s | ≤ 120 s（M2 §7.3） |
| 5 万行导入单次（`BenchmarkImport50k`，1x） | 18.37 s/op | ≤ 120 s（M2 §7.3） |
| CRDT 单次合并（1 万字符，`BenchmarkCRDTMerge`，1x） | 20.9 µs/op | p95 ≤ 5 ms（M2 §7.3） |
| 视图分组取数（10 万行，`BenchmarkViewGrouped100k`，1x） | 72.5 ms/op | p95 ≤ 300 ms（M2 §7.3） |

说明：

- 三条收口基准是 19 号票补齐的 §7.3 场景（此前只有聚合/搜索/导出/导入用例的墙钟数字）。`-benchtime=1x`
  是单次实测，不是 p95；p95 的墙钟门限由 `ONP_PERF=1` 的用例承担。三条都留有一个数量级以上的余量，
  合并路径（21 µs）与分组取数（72 ms）都远离门限。
- 单次实测会随本机负载波动（同一分支两次实跑：导入 18.4 s 与 23.4 s，分组取数 66.8 ms 与 72.5 ms），
  上表取收口提交上的那次；结论请看数量级的余量，不要按毫秒对比。
- 5 万行导入的两行是两条路径的同一场景：`TestFiftyThousandRowsImportCompletely`（含解析、校验、事务写入与
  序号推进的整条 HTTP 链路）与 `BenchmarkImport50k`（工作池 + 任务等待，每轮换一张新表）。

- 聚合 p95 最接近门限（293 ms / 400 ms），是 M2 新增路径里唯一需要留意的；它已经是单表 + 生成列 +
  分组表达式索引的实现，进一步优化属于下一次性能专项。
- 搜索 p95 只统计查询路径（索引已在 10 万行数据上建好）；索引维护成本体现在写入侧，未单独计时。
- 导入 23.78 s 含解析、校验、单事务写入与序号推进；内存不随行数线性增长（流式解析、流式产物）。

## 收口修复（19 号票）

两轴评审（Standards + Spec）确认的缺陷在 `m2/19-review-fixes` 上修复，不改变已验收的外部行为，除下文
明确列出的语义校准。按 A/B/C/D 四组提交：

| 组 | 内容 | 结果 |
|---|---|---|
| A 必改 | 共享令牌查询回归唯一错误分类器：`db.One("share token", row, rowErr)`，删掉手写 `errs.Internal(rowErr)` 与随后的「nil 错误再调一次 `db.One`」；generic 404 在本切片改写成 403 `view.share_token_invalid` | 契约不变（未知/撤销/过期/跨租户仍是同一个 403），`errs.Internal(err)` 白名单用量不增 |
| B 去重 | ① 记录历史的 `limit.page_size_exceeded` 复用 `pagination.PageSizeExceeded`（查询侧同一构造也改用它，手写构造从 3 处降为 1 处）；② `internal/io` 删掉 `paginationOffset`，直接调 `pagination.Offset`；③ `views` 与 `query` 的 `limitProvider` 收敛为 `configsvc.PageLimitProvider` 一处，四个调用点共用 | 行为不变；`query.Deps.Config` 由自带 `LimitProvider` 接口改为 `*configsvc.Service`（装配只改 `internal/app` 与 collab harness 两处） |
| C 契约 | ① 注册并发射 `export.submit/succeed/fail/expire`（`internal/audit/actions.go` + `internal/io` 导出 + 审计异步导出 + 产物过期扫描，与 `job.*` 并存）；② `GET\|PATCH /v1/views/{view_id}` 响应补 `warnings[]`（复用 `views.EffectiveRead`，即 `config.readPlan` 的降级告警）；③ 导出列投影改调 `views.EffectiveRead`，删除 `internal/io` 自写的 `visibleFields`（D8.1 唯一出口）；④ 补三条 §7.3 基准 | openapi 的 `View` schema 与两个操作的响应说明同步；三条基准见「性能」 |
| D 规格校准 | 主体被删的降级语义改为「创建者与存活主体仍可见，其余不可见」（代码本已如此，只改规格）；`job.expired`/`job.lease_expired` 由 `GET /v1/jobs/{job_id}` 的 `error.code` 暴露；`export.*` 审计动作进 F-IOF-002/F-IOF-006 | `FEATURES.md`、`docs/views.md`、`docs/imports-exports.md` 同步 |

门禁与基线（本分支实跑）：`gofmt -l .` 无输出；`go vet ./...`、`go build ./...` 通过；
`py scripts/validate_openapi.py` 通过（`paths=115 operations=168 schemas=46 refs=423`）；
`py scripts/check_conventions.py` 全 OK；`go run ./scripts/harnessmetrics` 通过——support 116,391 B
（基线 153,600，未上调）、构造点 30（基线 30，未上调）。新增的两处 harness 变更是签名放宽
（`newHarness` 接受 `testing.TB`、`readAll`/`decodeJSON`/`jobOf`/`lastID` 接受 `testing.TB`），
让 §7.3 的三条基准复用同一份 `testutil.NewStackWith` 装配，没有新增构造点。

## 能力边界与已知限制

- **单实例**：协同广播、限流、判定缓存、任务 worker 与产物存储都在进程内/本机。多实例需要共享发布者、
  共享限流/缓存与对象存储（见 [deployment.md](deployment.md) §9.4）。
- **协同**：文本是字符级 CRDT（Yjs V1/V2 线格式兼容）；非文本字段仍是单元格级 LWW 语义。降级路径
  （缺基线、状态损坏、与渲染值分歧）回落段落级合并并告警，不丢文本但会丢字符身份。
- **视图配置协同**：独立版本空间，补齐语义是「快照一致」（断线后重拉视图覆盖本地），不做视图 op 重放。
- **共享**：共享令牌只解锁视图，仍需登录；不存在匿名公开链接。
- **表单**：M2 只做配置读写与校验，公开提交端点属 M3（保持 404 语义）。
- **查找引用**：只允许一跳，不可排序、不可聚合；对端不可读时值为 null 且不泄露存在性。
- **搜索**：只覆盖文本字段；分词模型变化后需要重建，重建期间搜索 409 `search.reindex_required`。
- **历史**：保留 180 天（`history.retention_days`）；超出窗口的恢复到 422，不假装成功。
- **导入/导出**：单次导入行数上限 100,000、文件上限 50 MiB；产物 7 天过期（410），任务记录 30 天。
- **未实现（M3–M5）**：公开表单、公式引擎、工作流、仪表盘、完整通知中心、附件字段、AI、页面、OIDC。

## 遗留与后续（M2 未收口项）

M2 的 19 张票与九条端到端用例全部完成，但 refactor-07 收尾（[retro](retro/2026-12-02-refactor-07.md) §8/§11）移交的开放项没有随里程碑关闭。它们属于 M2 的债，按 M2 跟踪（`M2-20`，票面在 `.scratch/m2-presentation/issues/20-m2-leftovers.md`），不并入 M3 的新功能范围。

| 项 | 现状 | 处置 |
|---|---|---|
| 审计/告警游标 | 已签名并按 `(created_at, id)` 定序；`M2-20b` 起 payload 再绑定资源与筛选指纹，跨列表/改筛选一律 422（兑现 FEATURES §5.4） | 已完成（`41a3ebf`）：旧游标一次性失效，客户端从第一页重来 |
| 视图取数 | 视图侧已解析可见性与字段裁剪后，`query` 又从 tableID 解一次 `records.ReadScope` | 已完成（`211ba3a`）：`Page` 拆成 `PrepareScope` + `PageInScope`，views 一次解析；分组取数与视图计划的残余记 20i |
| 表级恢复 | 单事务；`RestoreRecordLimit`=10,000 是规格常量。分批会同时违反 F-CLB-005 的「单事务」与「取消 → 事务整体回滚」 | 已裁决 M2 不分批（[ADR-0015](adr/0015-table-restore-batching.md)）；`setProgress` 相位覆盖已修、取消/并发/失败证据已补（`9b84f44`） |
| 表级历史行谓词 | 已裁决：完整判据下沉到单元格（去掉 `completeSince`/`cellsCovered` 两个代理指标），行谓词改由 query 编译、对 records 后置绑定 | 已完成（`846e3f8`，M2-20j）：判据收在单元格、`history.incomplete` 逐单元格并带 `field_id`；行谓词经 `records.RowScopeCompiler` 在恢复读的 SQL 里限定行集；见 [ADR-0016](adr/0016-history-predicate-inversion.md) |
| 门禁棘轮 | support 116,749 B（合并态实测；目标 61,440）、构造点 29/29、`errs.Internal` 26、自造 cause 8、`db.One` 值无关调用 87（零余量） | 已冻结到实测（`a727541`）：新增 `scripts/check_ratchets.py`（抬高即红）、`make gate`、CI 排除备份 ref |
| lint | 钉 v1.64.8（spec D13），v2 迁移另开票 | 已迁到 v2.5.0：`staticcheck` 钉 `SA*` 保持 v1 等价，本地与 CI 共用 `make lint`（`93e2d99`） |

已核销、不再跟踪：关系字段干跑 panic（`37f44a9`）、14 处 not-configured 守卫（refactor-08）、`m2-integration` 与 `main` 不同源（现同一 commit `544cb6d`）；不缓冲 body 的幂等指纹已作为已知限制写在 [api/overview.md](api/overview.md)。

## 与 M1 的差异

| 维度 | M1 | M2 |
|---|---|---|
| 视图 | 只有 grid，分组被拒 | 五种类型 + 分组摘要 + 共享令牌 + 表单配置 + 配置协同 |
| 协作 | 逐单元格广播、段落级合并 | 字符级 CRDT（Yjs 兼容）、评论/@提及/通知、字段级历史与恢复 |
| 数据进出 | 无导入导出（仅审计同步 CSV） | CSV/JSON/xlsx 导入导出、干跑报告、异步任务与产物、异步审计导出 |
| 关系 | 单向哑链接、无反向索引 | `record_links` 边表为事实源、双向关联镜像、查找引用单跳求值 |
| 检索 | 全表顺序扫（文本字段无索引） | 聚合与分组、中文分词搜索与高亮、分词模型自检与重建 |
| 异步 | 无 | `jobs`/`job_artifacts` 基座，导入/导出/恢复/重建/审计导出共用 |
| 存储 | `records.data` 单一事实源 | 边表与 CRDT 是事实源，`records.data` 的关联值与文本是派生快照 |
| 保留 | 协同 168 小时 | `collab.resume_max_ops`（补齐）+ `history.retention_days`（历史）两个窗口 |
| 契约 | 158 operations | 168 operations（115 paths），M2 占位全部翻转，无 `x-reason` 残留 |
| harness | support 101,356 B / 28 构造点 | support 116,391 B（基线 153,600）/ 30 构造点 |
