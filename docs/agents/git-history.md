# Git 历史：每个 milestone 收尾时线性化

本文件记录一条长期约定：**每个 milestone 的最后一步**（所有工单合入、CI 绿、文档与 `.scratch` 清理完成后）把该 milestone 的提交历史扁平化、线性化。历史卫生属于交付物，不是可选的收尾清理。

## 目标（可检查）

- `git log --graph` 的并行轨道 **≤3 列**（用 `scripts/flatten-history.sh --check` 校验）。
- 不 squash：每个原子提交都保留，数量只允许因「消除冗余 merge」而减少。
- 每个提交的 **message、author、author date、committer date** 不变。
- 内容等价：重写前后 `git rev-parse <branch>^{tree}` 完全一致。
- 优先 rebase / cherry-pick 重放，不用 merge 制造新拓扑。

## 不允许

- 用 squash 把多个提交压成一个。
- 改写提交消息、作者或日期来「整理」历史。
- 丢弃任何非 merge 提交。
- 未经团队同意 force-push 已共享的远端分支。

## 步骤

1. 备份：`git tag -a pre-flatten/<date> <tip>` 并 `git branch history/pre-flatten <tip>`。
2. 演练：在镜像 clone（`git clone --no-hardlinks <repo> <tmp>`）里先跑一遍，确认 tree 一致再回到主仓。
3. 重写：运行 `scripts/flatten-history.sh`（默认重放当前分支；参数为 `<root> <tip>` 可指定范围）。
4. 校验（脚本输出 + 人工确认）：
   - `git rev-parse HEAD^{tree}` 与备份一致；
   - 非 merge 提交的 `author|author date|subject` 多重集与备份完全一致；
   - `git rev-list --count` 的减少量等于被消除的 merge 数；
   - `git log --graph --oneline` 的最大并行轨道 ≤3；
   - `go build ./... && go vet ./... && go test ./...` 全绿（tree 相同则必然等价）。
5. 留档：把被消除的 merge（hash/author/date/message）与 patch 被重新锚定的提交清单写入 `docs/retro/<date>-<milestone>.md`。
6. 更新分支：把里程碑分支与集成分支指向新 tip，保留 backup tag/branch；推送需团队确认。

## 取舍（必须知道）

- 分支被 rebase 到新主线后，冲突解决会被吸收进被重放的提交：**patch hunk 会变，内容不变**。这是 rebase 优先策略的必然代价，清单要留档。
- 被消除的 merge 仅限同步型 merge（`Merge branch '<main>' into <branch>` 一类）；带冲突解决内容的 merge 会被重建。
- 重写后提交 hash 全变；引用旧 hash 的文档、issue、CI 记录需要同步更新。

## 校验命令

```bash
# 最大并行轨道数（pipes + 1）
git log --graph --oneline | awk '{ n=gsub(/\|/,"|"); if(n>m)m=n } END { print "columns=" m+1 }'
# tree 是否一致
git rev-parse HEAD^{tree} pre-flatten/<date>^{tree}
# 非 merge 提交身份集合比对
diff <(git log --no-merges pre-flatten/<date> --format='%an|%ad|%s' | sort) \
     <(git log --no-merges HEAD --format='%an|%ad|%s' | sort)
```

## milestone 收尾清单（强制执行）

milestone 的最后一个 feature 合入后，按顺序执行；任何一步失败都不得宣布 milestone 完成：

1. 所有工单合入、CI 绿、`.scratch/<feature>/` 已清理、稳定约定已沉淀。
2. 按 `docs/agents/documentation.md` 更新文档金字塔（README / ARCHITECTURE / CHANGELOG / 验收记录等；无变化项注明）。
3. `make milestone-check` 全绿（OpenAPI 校验 + harness ratchet + 机械约定门禁 + 历史列数 + vet）。
4. 备份：`git tag -a pre-flatten/<date> <tip>`、`git branch history/pre-flatten <tip>`。
5. 在镜像 clone 演练后运行 `scripts/flatten-history.sh`；确认 tree 一致、提交身份集合无差异、列数 ≤3。
6. 把被消除的 merge 与被重新锚定的提交写入 `docs/retro/<date>-<milestone>.md`。
7. 移动里程碑分支与集成分支引用，保留 backup tag/branch；推送需团队确认。

`make history` 只做列数检查，可随时运行；`make milestone-check` 是收尾闸门。

## 触发点

- milestone 最后一个工单合入后；
- 发布（打 tag）前；
- 团队约定的大型重构收尾（例如 refactor-01…06 这一类跨多个切片的改造）。
