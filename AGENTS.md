# ONP-backend

## Agent skills

### Issue tracker

issues/tickets 以本地 Markdown 存放在 `.scratch/<feature>/`，只留本地、不推送云端。详见 `docs/agents/issue-tracker.md`。

### Triage labels

沿用五个默认标签：`needs-triage`、`needs-info`、`ready-for-agent`、`ready-for-human`、`wontfix`。详见 `docs/agents/triage-labels.md`。

### Domain docs

single-context：根目录 `GLOSSARY.md` + `docs/adr/`。详见 `docs/agents/domain.md`。

### Test database

测试（单元、集成、契约）统一使用 **embedded-postgres** 启动临时 PostgreSQL，不依赖外部数据库或共享实例；生产与部署仍通过 `DATABASE_URL` 使用外部 PostgreSQL。详见 `docs/testing.md`。

### Reference material

`docs/reference/feishu-bitable/` 是立项期对飞书多维表格的调研底稿，仅作长期对照参考，**不随实现阶段清理**；正式规格以根目录 `FEATURES.md` 为准。
