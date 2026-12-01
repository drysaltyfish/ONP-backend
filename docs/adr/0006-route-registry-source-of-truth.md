# 路由注册表是挂载与规格的单一事实来源

路由存在三处：各切片的 Mount 调用、docs/api/openapi.yaml 的 paths、5 个 per-package 契约测试里硬编码的路径清单。三者互不校验，结果是规格里 76 个 operation 没有任何说明——既可能是「还没到里程碑」，也可能是「漏实现」，评审时无法区分；认证白名单又手写在 identity.PublicPaths 与 app.go 两处，与路由注册同样会漂移。

决定：路由以代码注册表为事实源。每个切片提供 Routes() []httpx.Route（method、path、auth、handler），app 用同一张表生成 chi 路由与公开路径判定；openapi.yaml 的每个 operation 必须声明 x-milestone: true|false，true 表示已挂载，false 必须带 x-reason: M<n> · F-XXX-nnn；CI 用规范化 method+path 做双向差集，任一方向不一致即阻断。非 JSON 路由（审计 CSV 导出、协同 WebSocket、健康探针）登记在 docs/api/routes.md，不参与差集。

## Consequences

- 新增端点只改一处注册表；规格与实现的一致性由 CI 保证，不再依赖评审记忆。
- 规格继续描述产品契约，不描述实现状态；未实现的能力以 x-milestone: false 保留，里程碑推进时按 x-reason 里的功能点编号翻转。
- 布尔门禁查不出「某里程碑承诺了但没做」，这类偏差必须靠功能点编号与 FEATURES.md 的里程碑矩阵交叉核对，因此 x-reason 的格式是硬约束。
- 路径参数名差异（{record_id} 与 {id}）需要在差集前规范化，规范化规则属于测试契约的一部分。