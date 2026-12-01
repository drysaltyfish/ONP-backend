# 文档体系与 milestone 更新约定

本文件定义项目的文档分层（金字塔）、README 的结构规范，以及每个 milestone 收尾时必须更新哪些文档。`scripts/check_conventions.py` 会机械校验关键结构，`make milestone-check` 是收尾闸门。

## 1. 文档金字塔

| 层级 | 文档 | 职责 | 读者 |
|---|---|---|---|
| L1 | [README.md](../../README.md) | 入口：是什么、为什么、5 分钟跑起来、导航 | 首次到访者、评估者 |
| L2 | [ARCHITECTURE.md](../../ARCHITECTURE.md) | 系统组成、请求流水线、模块职责、关键决策索引 | 准备深入使用或贡献的人 |
| L2 | [CONTRIBUTING.md](../../CONTRIBUTING.md) | 环境、测试、门禁、提交/PR、milestone 文档更新 | 贡献者 |
| L3 | [FEATURES.md](../../FEATURES.md) · [docs/m1-acceptance.md](../m1-acceptance.md) · [docs/m2-acceptance.md](../m2-acceptance.md) | 产品契约、里程碑矩阵、验收证据 | 产品、验收、评估者 |
| L3 | [docs/api/overview.md](../api/overview.md) · [openapi.yaml](../api/openapi.yaml) · [routes.md](../api/routes.md) · [collab-protocol.md](../api/collab-protocol.md) | 接口契约与协议 | 集成者 |
| L3 | [data-model](../data-model.md) · [records](../records.md) · [queries](../queries.md) · [views](../views.md) · [link-field](../link-field.md) · [audit-alerts](../audit-alerts.md) | 数据与读写语义 | 集成者、贡献者 |
| L3 | [comments](../comments.md) · [crdt](../crdt.md) · [imports-exports](../imports-exports.md) · [jobs](../jobs.md) · [lookup](../lookup.md) · [search](../search.md) | M2 协作、进出与检索语义 | 集成者、贡献者 |
| L3 | [docs/deployment.md](../deployment.md) · [docs/testing.md](../testing.md) | 部署运维、测试方法 | 运维、贡献者 |
| L4 | [GLOSSARY.md](../../GLOSSARY.md) · [docs/adr/](../adr/) | 领域语言、架构决策 | 所有人、审计者 |
| L4 | [CHANGELOG.md](../../CHANGELOG.md) · [SECURITY.md](../../SECURITY.md) | 变更记录、安全模型与报告 | 维护者、升级者、安全研究者 |
| L4 | [docs/third-party.md](../third-party.md) | 直接依赖与许可清单（合规审阅） | 维护者、审计者 |
| L4 | [docs/agents/](.) · [docs/retro/](../retro/) | 工程约定、历史留档 | 代理与维护者 |

原则：README 是**分发枢纽，不是手册**；架构文档属于 `ARCHITECTURE.md`，接口细节属于 `docs/api/`。

## 2. README 结构（按读者提问顺序）

1. 项目名 + 一句话定位（≤120 字符，独立成行）。
2. 3–5 枚关键徽章（CI、语言、数据库、契约版本），克制为要。
3. “一次请求长什么样”（后端项目没有 UI 时，用最小可复制的终端片段代替截图）。
4. **为什么（Why）**：痛点命名 + 与替代方案的差异（这是最容易缺失的一层）。
5. 核心能力：按能力域排表，不按代码目录。
6. 快速开始：前置条件 → 每个命令独立代码块 → 可验证输出。
7. 配置：变量表 + 指向 `.env.example` 与部署文档。
8. 技术栈与目录结构：折叠块或表格，不占主路径。
9. 已知限制与不做什么：诚实边界。
10. 文档导航：按金字塔列出 L2–L4 与读者。
11. License：**必须是最后一节**；没有许可证时如实说明。

反模式：只有 How 没有 Why；把架构塞进 README；示例带省略号或依赖隐式知识。

## 3. 按角色的出口

- **评估者**：首屏 → Why → 快速开始 → 已知限制，到此可决策。
- **集成者**：README → docs/api/overview → openapi → 数据/查询语义文档。
- **贡献者**：README → CONTRIBUTING → docs/agents/*。
- **维护者/审计者**：CHANGELOG、ADR、SECURITY、docs/retro。

## 4. Milestone 收尾必须更新

milestone 的最后一个 feature 合入后，除历史线性化（[git-history](git-history.md)）外，按变化更新下列文档；没有变化的项在留档里注明“无变化”：

| 文档 | 何时更新 |
|---|---|
| `README.md` | 核心能力、已知限制、快速开始、徽章（版本/CI）变化时 |
| `ARCHITECTURE.md` | 模块职责、请求流水线、部署拓扑、新 ADR 时 |
| `FEATURES.md` + `docs/<milestone>-acceptance.md` | 范围变化；验收指标与实测证据 |
| `CHANGELOG.md` | 每个 milestone 追加一节（Added/Changed/Fixed/Security） |
| `SECURITY.md` | 认证/授权/密钥/已知风险变化时 |
| `docs/deployment.md` | 部署方式、环境变量、备份/升级流程变化时 |
| `docs/api/` | 契约变化：openapi、overview、routes、collab 协议 |
| `docs/adr/` | 任何难以回退的设计决策（M2：0008–0013） |
| `GLOSSARY.md` | 新的领域术语 |
| `AGENTS.md` / `docs/agents/*` | 新的长期工程约定 |
| `docs/retro/<date>-<milestone>.md` | 里程碑留档（含被消除的 merge、被重锚定的提交、复盘项） |

顺序：先更新文档 → `make milestone-check` → 线性化历史 → 留档。

## 5. 机械门禁

`scripts/check_conventions.py` 的文档检查：

- 必需文件存在：README、ARCHITECTURE、CONTRIBUTING、CHANGELOG、SECURITY、FEATURES、GLOSSARY、docs/api/overview.md、docs/api/openapi.yaml、docs/deployment.md、docs/agents/documentation.md（脚本里的 `REQUIRED_DOCS`）。
- README ≤260 行，小节顺序固定（为什么 → 核心能力 → 快速开始 → 配置 → 已知限制 → 文档导航 → License），License 必须是最后一节。
- 上述文档中的相对链接必须存在（`LINK_CHECKED_DOCS`，防止重构后链接腐烂）。
- **人工但要遵守的约定**：里程碑验收文档（`docs/m<n>-acceptance.md`）与它引用的能力文档必须同时出现在 §1 金字塔里；脚本不校验这一步，所以新增能力文档时由作者补齐 §1 与 README 的导航，评审时检查。
- README ≤260 行，且小节顺序符合上面的结构（License 必须是最后一节）。
- 上述文档中的相对链接必须存在（防止重构后链接腐烂）。

这些检查随 `make conventions` 与 CI 执行；破坏结构的提交会失败。
