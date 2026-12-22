# Standalone 管理权限

管理 API 的顶层 `rbac` 对应[官方策略与预设](https://docs.solo.io/agentgateway/standalone/latest/documentation/configuration/security/ui-access-control/about/)。它不改变网关流量的 `roleBindings`。已有目录部署暂时保留 `config.rbac`，同一进程不能同时配置两者。

1. 按[官方安全说明](https://docs.solo.io/agentgateway/standalone/latest/documentation/setup/ui/secure-ui/)先在 `ui.policies` 配置认证。私有 admin listener 不受这些规则限制，请勿对外开放。默认的 `coarse` 允许所有通过认证的调用者管理配置。
2. 在配置文件顶层加入以下策略，按实际 IdP 修改组名。先验证管理员的 ID token 含相应组，再切换为 `fine-grained`。保留本地 admin listener 的恢复途径。
3. 执行 `agentgateway --validate-only -f config.yaml`。从 UI 监听地址验证不同账号的 `/api/config/resources`、`/api/config/raw` 和具体的读写操作。校验失败时恢复之前的配置，避免通过关闭认证恢复访问。

```yaml
rbac:
  mode: fine-grained
  policies:
  - name: admins
    subjects:
    - group: platform-admins
    preset: admin
  - name: developers
    subjects:
    - group: developers
    preset: self-service
  - name: auditors
    subjects:
    - group: auditors
    preset: viewer
  - name: routes
    subjects:
    - user: alice@example.org
    grants:
    - resource: traffic.route
      access: manage
      scope:
        names: [public]
```

策略按任一主体匹配，多个策略、预设与 grants 的授权取并集。默认用户依次取 API key 的保留所有者、JWT email 和 sub，组来自 JWT groups。自定义字段使用 `config.standardAttributes.user`、`config.standardAttributes.group`。修改归属前校验历史日志、预算和密钥记录。自定义 CEL 必须使用可信声明。viewer 可以读取其他用户的密钥和模型中内联的配置，请只分配给受信人员。

当前交付覆盖文件策略、资源列表与写入、日志和分析的本人范围。旧版按密钥计数的预算没有可信主体，不能据显示名判定归属，因此默认不会出现在个人额度中。主体预算、审批、数据库中编辑管理策略以及菜单和操作对齐分别在后续任务中验收。

## 校验虚拟密钥的创建人与轮换

[官方 Key owners](https://docs.solo.io/agentgateway/standalone/latest/documentation/llm/cost-controls/virtual-keys/#key-owners) 区分登录用户创建的键和本地管理端口、文件创建的键。通过管理网关签发时，后端根据可信身份写入 `metadata["agentgateway.dev/owner"]`。编辑和轮换保留原 owner。客户端不能添加或转移该字段。无 owner 时不会取当前查看者补齐。文件中显式指定的元数据属于受信配置。

在仓库根目录，将 AGW_TEST_TENANT_DATABASE_URL 设为独立、可丢弃的空 PostgreSQL 库，准备 Python cryptography、pnpm 前端依赖和 Playwright Chromium。不要使用生产数据库。测试使用本机监听器、临时签名身份和文件 JWKS。它不连接真实 IdP 或付费模型。

```bash
(cd ui && pnpm build)
cargo build --locked -p agentgateway-app --features ui,schema
export AGENTGATEWAY_BIN="$PWD/target/debug/agentgateway"
export AGW_TEST_BROWSER=1 AGW_SCREENSHOTS="$(mktemp -d)"
python3 examples/standalone-rbac/verify.py --owners
```

分别用 self-service、viewer 和 admin 验证权限。自助用户从 Virtual Keys 选择 New key，签发本人 LLM 密钥。编辑时在 Key value 旁为 `agw_sk_` 开头的密钥选择 **Regenerate**，其他密钥选择 **Edit** 并填入新值。默认在 HTTPS 或 localhost 上仅保存哈希。保存后复制一次新密钥，确认旧密钥返回 401。请勿上传凭据、数据库连接或展示明文的截图。

[官方轮换说明](https://docs.solo.io/agentgateway/standalone/latest/documentation/llm/cost-controls/virtual-keys/)规定每个密钥值独立计数。轮换保留管理 ID、所有者和配置，新值的密钥预算从零开始。旧值的账本保留，切勿复用旧密钥。需要跨密钥限制个人用量时，使用用户维度预算。

### 从按管理 ID 计费的版本升级

1. 冻结配置和密钥变更。检查带预算的文件密钥，不要把 64 位小写十六进制串用作自定义 `agentgateway.dev/id`，以免与历史凭据摘要混淆。遇到冲突先核对账本归属。
2. 停流，等各副本完成用量写回，记录当前窗口和用量。停止全部旧副本，备份配置和数据库。新旧版迁移方向相反，禁止共用数据库滚动升级。
3. 跨路由引用同一密钥及同名预算时，确保管理 ID 和预算定义一致。一个管理 ID 对应的同名预算不能映射到不同凭据。保持密钥、预算名称、单位及窗口不变，启动新版。网关在事务中把旧 ID 对应的兼容用量合入当前密钥账本。核对迁移日志和各副本当前窗口用量，确认符合预期后再放流和开放轮换。如需回退，停流后先单独核对升级后的新增用量，再恢复备份和旧版本。禁止直接用旧版连接迁移后的数据库。

## 查看和重置个人额度

在 Cost Management 的 Budgets 页展开预算。每个范围单独显示已用、剩余和周期。达到 80% 时显示 Near limit，达到上限时显示 Exceeded。实际已用可超过上限，剩余最低为零。没有设置 `window` 的预算显示 Never resets。Usage unavailable 表示当前没有可验证的数据。

- `self-service` 只能查看 `subject.user` 精确匹配本人的预算。如果还指定了 `subject.group`，用户也必须属于该组。仅指定组或使用用户通配符都不属于个人预算。
- `viewer` 可以查看获准访问的预算。只有对目标持有 `llm.budget` 的 `manage` 权限时，才能从具体范围的操作菜单选择 **Reset usage**。确认后仅清空该范围当前窗口的用量，无窗口时清空累计用量。限额、同一用户的其他预算及已产生的日志都保留。
- 使用 PostgreSQL 或 SQLite。其他副本尚未写回的用量可能随后出现。新版在用量写回时将 Standalone 属性预算的名称和范围保存在数据库的 `budget_attribute_scopes` 中。其他副本在同步后可查看和重置这些范围。旧版只有摘要的历史行需要再次匹配并写回才能补齐标签。升级时为数据库用户授予表结构迁移权限，限制账本及备份的读取权限。不要将凭据或敏感信息用作自定义维度值。K8s 沿用 Budget 条目授权和遥测视图，无此 Standalone 重置操作。

依据[官方属性预算文档](https://docs.solo.io/agentgateway/standalone/latest/documentation/llm/cost-controls/budget-limits/attribute-budgets/#manage-budgets-in-the-ui)。按上文准备独立空测试库和浏览器，执行 `python3 examples/standalone-rbac/verify.py --budgets`。测试使用本地模拟模型，标准属性中的固定测试身份只用于构造样例流量。

## 按个人查询用量

在使用 PostgreSQL 的配置中合并以下字段。确保密钥所有者由服务端维护，JWT 已校验签发方和受众，且两种认证使用相同的稳定用户 ID。不要从客户端请求头读取归属。

```yaml
config:
  standardAttributes:
    user: 'coalesce(apiKey["agentgateway.dev/owner"], jwt.sub, null)'
  logging:
    database:
      enabled: true
```

以 `self-service` 登录，在 Analytics 选择时间段、模型、Virtual key 和统计指标。CSV 导出当前查询的分组数据。Tracing 和 Analytics 分别检查 `logs` 和 `analytics` 权限。历史查询使用请求发生时的用户和密钥名称，撤销密钥不会删除日志，同名密钥可合并显示。限制日志库和导出文件的访问，按数据敏感性设置保留期。

图表按已记录请求估算费用。缺失单价时检查 CSV 的 `unpriced_requests`，部分已知的费用仅包含可估价的请求。未采集日志无法推断用量，实际额度以 Budgets 账本为准。K8s 的预算遥测不自动提供个人请求日志。使用前文的 `--owners` 测试验证同组两人的筛选、详情和导出范围。
