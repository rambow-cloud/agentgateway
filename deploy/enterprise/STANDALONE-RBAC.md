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

分别用 self-service、viewer 和 admin 验证权限。自助用户从 Virtual Keys 选择 New key，签发本人 LLM 密钥。编辑时在 Key value 旁选择 Edit 并填入替换值，保存后旧值失效。[官方说明](https://docs.solo.io/agentgateway/standalone/latest/documentation/llm/cost-controls/virtual-keys/)描述按键值重新计数。当前仓库带 agentgateway.dev/id 的键按稳定 ID 保留原用量，只有缺少 ID 的键才按值重新计数。不要依赖轮换清空额度。请勿上传凭据、数据库连接或展示明文的截图。
