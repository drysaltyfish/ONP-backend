# 领域文档

工程类技能在探索本仓库代码时，如何消费本仓库的领域文档。

## 探索之前先读这些

- 根目录的 **`GLOSSARY.md`**；或
- 根目录的 **`GLOSSARY-MAP.md`**（如果存在）：它指向每个上下文各自的 `GLOSSARY.md`，把与当前话题相关的都读一遍。
- **`docs/adr/`**：读与你要改动的区域相关的 ADR。多上下文仓库中，还要看 `src/<context>/docs/adr/` 里上下文范围内的决策。

如果这些文件不存在，**静默略过**。不要指出它们缺失，也不要主动提议提前创建。`/domain-modeling` 技能（经 `/grill-with-docs` 和 `/improve-codebase-architecture` 触达）会在术语或决策真正被敲定时再懒创建。

## 文件结构

本仓库是单上下文（single-context）：

```
/
├── GLOSSARY.md
├── docs/adr/
│   ├── 0001-<slug>.md
│   └── 0002-<slug>.md
└── src/
```

## 使用 glossary 的词汇

当你的产出命名了某个领域概念（议题标题、重构提案、假设、测试名），就使用 `GLOSSARY.md` 中定义的术语。不要漂移到 glossary 明确回避的同义词。

如果你需要的概念还不在 glossary 里，这是个信号：要么你在发明项目不用的语言（重新考虑），要么存在真实缺口（留给 `/domain-modeling`）。

## 标记 ADR 冲突

如果你的产出与既有 ADR 相矛盾，要明确暴露出来，而不是悄悄覆盖：

> _与 ADR-0007（event-sourced orders）矛盾，但值得重开，因为……_
