# Standalone 属性预算

在网关配置中设置数据库。多个实例请使用同一 PostgreSQL 数据库。下面的本地示例使用 SQLite，启动前设置 OPENAI_API_KEY 和 TEAM_KEY。请求需要携带 TEAM_KEY 作为 Bearer 凭据。

```yaml
config:
  database:
    url: sqlite://./data.db
llm:
  models:
  - name: gpt-4o-mini
    provider: openAI
    params:
      model: gpt-4o-mini
      apiKey: "$OPENAI_API_KEY"
  policies:
    apiKey:
      mode: strict
      keys:
      - key: "$TEAM_KEY"
        metadata: {name: team-key, group: engineering}
        budgets:
        - name: daily
          limit: {unit: Tokens, amount: 50000}
          window: {rolling: 24h}
          onBudgetExceeded: Block
  budgets:
  - name: daily
    subject: {group: "*", model: "*"}
    onUnresolvedSubject: Block
    limit: {unit: Tokens, amount: 100000}
    window: {rolling: 24h}
    onBudgetExceeded: Block
  - name: total
    limit: {unit: USD, amount: 20.123456789}
    onBudgetExceeded: Audit
  onNoMatchingBudget: Allow
```

每个组和模型组合有独立计数。同名密钥额度单独计数。无 subject 的 total 匹配所有推理请求，省略 window 表示永不重置。USD 依赖可用的模型定价。响应返回后才会记录用量，达到 Block 上限后的下一次匹配请求返回 429。实例每 5 秒刷新数据库，多个实例之间存在同步延迟。

解析失败时，若其它已解析的条件都满足，onUnresolvedSubject 为 Block 的条目返回 403 和 unresolved_budget_subject。默认 Allow 会跳过该条目。移除 total 后可用 onNoMatchingBudget 控制未命中行为。模型列表、未解析的透传数据、实时会话和 Token 计数请求不检查属性预算。

在指标端点检查 agentgateway_budget_unresolved_subject_rejections_total 和 agentgateway_budget_no_match_requests_total。后者按[配置 Schema](https://docs.solo.io/agentgateway/standalone/latest/reference/configuration/config.json)只使用 action 标签。旧示例中的 reason 标签未采用。

本阶段提供固定窗口和永久额度。自然月年、通知渠道、按作用域查看与重置用量另行交付。现有密钥用量端点不混入属性计数。

参考 [属性预算](https://docs.solo.io/agentgateway/standalone/latest/documentation/llm/cost-controls/budget-limits/attribute-budgets/) 和 [按密钥计费](https://docs.solo.io/agentgateway/standalone/latest/documentation/llm/cost-controls/budget-limits/per-key/)。
