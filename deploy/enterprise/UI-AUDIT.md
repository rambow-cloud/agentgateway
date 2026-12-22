# 企业 UI 双模式审计

本表记录 M12 开发起点，浏览器实测图和官方原图并列见 [#65](https://github.com/rambow-cloud/agentgateway/issues/65)。官方 [Kubernetes Explore](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/explore/) 和 [Standalone UI](https://docs.solo.io/agentgateway/standalone/latest/documentation/setup/ui/launch-ui/) 有各自的导航。项目共用同一个 Shell，在不同部署下核对同一组用户可见能力。表中「缺」表示缺少对应页面或证据。

| 菜单 | 当前相对 /ui/ 的路由 | 基线与后续验收 |
|---|---|---|
| Dashboard | ./ | 当前为库存概览，缺 Kubernetes 首页流量面板 #167、#168 |
| Playground | llm/playground | 有模型选择，仍需受控推理联调 #87 |
| Composable MCP | 缺 | 核对 OpenAPI 组合与部署 #150 |
| Tracing | llm/logs | 当前为日志，集群未接遥测 #156–#159 |
| Cost Management | llm/costs | 集群现为旧月预算，缺完整标签页和状态 #133–#137、#162、#164 |
| Dimensions | 缺 | Scopes、Custom Attributes #100、#101 |
| Virtual Keys | access/api-keys | 集群目前为摘要绑定，缺 Key Set 和一次展示 #141、#142 |
| Connectors | 缺 | 需 Identity Service 与功能开关 #149 |
| Gateways | inventory/gateways | 列表已接入，详情 #82 |
| Routes | inventory/routes | 本地显示目标数量，集群显示引用 #83 |
| Destinations | inventory/destinations | 本地仅列 llm.provider，测试中的命名 HTTP 后端缺失 #84 |
| Models | inventory/models | 本地模型别名和集群模型匹配规则不同 #85 |
| Policies | traffic/policies | 需核对目标和附着状态 #86 |
| Elicitations | 缺 | 用户交互授权 #151 |
| Users & roles | access/directory | 扩展。集群为管理授权，本地为人员目录 #38、#39 |
| Client Setup | access/client-setup | 复用现有入口，检查模型可见性 #87 |
| Settings | settings | 核对 UI、Client Setup、Observability 三个子页签，截图选中 Observability #69 |

## 重放

使用同一次前端构建的静态文件和嵌入这些文件的 Standalone 二进制。要求 Node、UI 已安装的 Playwright Chromium、Go、隔离的空 PostgreSQL 和 [envtest 工具](contracts/README.md)。仅在本地测试机上运行。第一终端设置 DATABASE_URL 指向专用临时库，AGENTGATEWAY_BIN 指向测试二进制。

```bash
export ADMIN_ADDR=127.0.0.1:17500 ADMIN_UI_ENABLED=true
export STATS_ADDR=127.0.0.1:17501 READINESS_ADDR=127.0.0.1:17502
"$AGENTGATEWAY_BIN" -f controller/pkg/enterprise/test-browser.yaml
```

第二终端在仓库根执行，KUBEBUILDER_ASSETS 指向本地 envtest 目录。禁止使用已有集群。

```bash
export AGW_TEST_BROWSER=1 AGW_UI_DIST="$PWD/ui/dist"
export AGW_SCREENSHOTS="$(mktemp -d)"
export AGW_STANDALONE_URL=http://127.0.0.1:17500/ui/
go test -v -count=1 -run '^TestNamespaceController$' ./controller/pkg/enterprise
diff "$AGW_SCREENSHOTS"/{standalone,kubernetes}/routes.json
```

Playwright 以 1360 × 1000 打开两个入口，比较菜单次序和路径。共用网关 ingress、路由 chat、目标 chat-provider 和模型 gpt-4o-mini。Standalone 由本地管理监听器访问，模型别名 team/fast。K8s 使用隔离的 API server、etcd 与测试入口注入的 manager 服务账号，另有可见性测试数据。两者的示例业务数据与授权机制有差异，不能据此认定登录和角色一致。

cost-off 为真实关闭集群成本功能，检查密钥和成本菜单以及 API。denied 为浏览器模拟 runtime 返回 403 的展示测试，不验证服务端身份。测试不调用付费模型。不得对生产环境运行或上传包含凭据的截图。
