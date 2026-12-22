# 企业 UI 双模式审计

## M12–M16 验收快照

[双模式原图与官方文档对照](https://github.com/rambow-cloud/agentgateway/issues/65#issuecomment-7956063078)覆盖 PR #321 的基础导航。使用同一套 [React 导航](../../ui/src/components/Shell.tsx)，按部署、权限和功能开关展示入口。下表链接到各阶段的实测截图，版本、测试身份和模拟服务以各条记录为准。官方图来自公开文档，未公开的画面不推定一致。

| 阶段 | 功能与路径（相对 `/ui/`） | 截图与验证范围 |
|---|---|---|
| M12 | 登录、权限 | 外部 OIDC [#69](https://github.com/rambow-cloud/agentgateway/issues/69#issuecomment-7931571493)，角色与菜单 [#72](https://github.com/rambow-cloud/agentgateway/issues/72#issuecomment-7953571903) [#73](https://github.com/rambow-cloud/agentgateway/issues/73#issuecomment-7953574089)，撤权 [#75](https://github.com/rambow-cloud/agentgateway/issues/75#issuecomment-7932266821)，管理员恢复 [#77](https://github.com/rambow-cloud/agentgateway/issues/77#issuecomment-7944782750)。空 issuer 的官方 autoAuth 待验证 #67、#70 |
| M12 | Inventory | 同名资源 [#79](https://github.com/rambow-cloud/agentgateway/issues/79#issuecomment-7944496866)、监听恢复 [#80](https://github.com/rambow-cloud/agentgateway/issues/80#issuecomment-7932741771)、筛选和深链 [#81](https://github.com/rambow-cloud/agentgateway/issues/81#issuecomment-7932584006)。网关 [#82](https://github.com/rambow-cloud/agentgateway/issues/82#issuecomment-7956973058)、路由 [#83](https://github.com/rambow-cloud/agentgateway/issues/83#issuecomment-7956758532)、目标 [#84](https://github.com/rambow-cloud/agentgateway/issues/84#issuecomment-7954984297)、模型 [#85](https://github.com/rambow-cloud/agentgateway/issues/85#issuecomment-7933257312)、策略 [#86](https://github.com/rambow-cloud/agentgateway/issues/86#issuecomment-7933446656) |
| M12 | `llm/playground`、`llm/logs` | 流式请求 [#87](https://github.com/rambow-cloud/agentgateway/issues/87#issuecomment-7933503031)，请求详情 [#87](https://github.com/rambow-cloud/agentgateway/issues/87#issuecomment-7953435710)，Tracing 权限 [#76](https://github.com/rambow-cloud/agentgateway/issues/76#issuecomment-7953258639)。完整观测报表另见 M17 |
| M13 | `access/directory` | 组织与工作空间 [#91](https://github.com/rambow-cloud/agentgateway/issues/91#issuecomment-7949364878)，成员 [#92](https://github.com/rambow-cloud/agentgateway/issues/92#issuecomment-7949798159)，停用 [#93](https://github.com/rambow-cloud/agentgateway/issues/93#issuecomment-7950028204)，IdP 同步 [#97](https://github.com/rambow-cloud/agentgateway/issues/97#issuecomment-7950483930)。[共享人员目录](directory/README.md)为项目扩展 |
| M14 | `llm/dimensions` | 层级 [#100](https://github.com/rambow-cloud/agentgateway/issues/100#issuecomment-7936273576)、自定义属性 [#101](https://github.com/rambow-cloud/agentgateway/issues/101#issuecomment-7945244648)、请求归属 [#104](https://github.com/rambow-cloud/agentgateway/issues/104#issuecomment-7951281649)。目录资源映射 [#111](https://github.com/rambow-cloud/agentgateway/issues/111#issuecomment-7952517569) 需单独启用，目前限 K8s HTTPRoute |
| M15 | `llm/costs` | 预算列表 [#133](https://github.com/rambow-cloud/agentgateway/issues/133#issuecomment-7935907275)、实时用量 [#134](https://github.com/rambow-cloud/agentgateway/issues/134#issuecomment-7939504698)、策略状态 [#119](https://github.com/rambow-cloud/agentgateway/issues/119#issuecomment-7938646951)、周期与重置 [#127](https://github.com/rambow-cloud/agentgateway/issues/127#issuecomment-7939074229) |
| M15 | 预算编辑 | 多条目 [#114](https://github.com/rambow-cloud/agentgateway/issues/114#issuecomment-7937279781)、主体选择 [#100](https://github.com/rambow-cloud/agentgateway/issues/100#issuecomment-7945537461)、创建 [#135](https://github.com/rambow-cloud/agentgateway/issues/135#issuecomment-7937277179)、换汇 [#136](https://github.com/rambow-cloud/agentgateway/issues/136#issuecomment-7937420499)、冲突与只读 [#137](https://github.com/rambow-cloud/agentgateway/issues/137#issuecomment-7937278545)。旧月预算切换见[迁移演练](BUDGET-ROLLOUT.md) |
| M16 | `access/api-keys` | 归属迁移 [#139](https://github.com/rambow-cloud/agentgateway/issues/139#issuecomment-7946696882)、轮换 [#140](https://github.com/rambow-cloud/agentgateway/issues/140#issuecomment-7947378882)、原生密钥列表 [#141](https://github.com/rambow-cloud/agentgateway/issues/141#issuecomment-7946489066)、一次展示 [#142](https://github.com/rambow-cloud/agentgateway/issues/142#issuecomment-7946490362)、撤销 [#143](https://github.com/rambow-cloud/agentgateway/issues/143#issuecomment-7950492048) |
| M16 | 个人额度与用量 | 预算过滤 [#144](https://github.com/rambow-cloud/agentgateway/issues/144#issuecomment-7935918652)、重置 [#145](https://github.com/rambow-cloud/agentgateway/issues/145#issuecomment-7947773611)、共享额度 [#146](https://github.com/rambow-cloud/agentgateway/issues/146#issuecomment-7947774471)、日志隔离 [#147](https://github.com/rambow-cloud/agentgateway/issues/147#issuecomment-7948384341)、无遥测状态 [#148](https://github.com/rambow-cloud/agentgateway/issues/148#issuecomment-7948385921) |
| M16 | `connectors` | [#149](https://github.com/rambow-cloud/agentgateway/issues/149#issuecomment-7948705816) 已验证列表、状态和撤销。[Playground 提示与目标定位](https://github.com/rambow-cloud/agentgateway/issues/149#issuecomment-7957266614)，[管理 API](https://github.com/rambow-cloud/agentgateway/issues/149#issuecomment-7956302662)。[会话失效](https://github.com/rambow-cloud/agentgateway/issues/149#issuecomment-7958080945)、[虚拟 MCP 授权期限](https://github.com/rambow-cloud/agentgateway/issues/149#issuecomment-7958218117)、[双用户复测](KUBERNETES.md#在本机复测两名用户的授权隔离)。OAuth 发起与重新连接待核对 |
| M16 | `composable-mcp` | [#150](https://github.com/rambow-cloud/agentgateway/issues/150#issuecomment-7954292717) 导入与部署预览，[#150](https://github.com/rambow-cloud/agentgateway/issues/150#issuecomment-7954760553) 进入共用 Playground。导出清单，用户自行应用 |
| M16 | 交互授权 | [#151](https://github.com/rambow-cloud/agentgateway/issues/151#issuecomment-7956450723) 已验证 Playground 授权提示与手动重试。STS 授权管理页待实现 |

[CRD 与配置对照](contracts/README.md)单独验证上游 Chart、资源定义和样例准入。基础导航复测使用仓库自带的兼容资源，不能替代原生策略、预算、密钥及外部服务联调。

## 开发前基线

本表记录 M12 开发起点，浏览器实测图和官方原图并列见 [#65](https://github.com/rambow-cloud/agentgateway/issues/65)。官方 [Kubernetes Explore](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/explore/) 和 [Standalone UI](https://docs.solo.io/agentgateway/standalone/latest/documentation/setup/ui/launch-ui/) 有各自的导航。项目共用同一个 Shell，在不同部署下核对同一组用户可见能力。表中「缺」表示缺少对应页面或证据。

| 菜单 | 基线相对 /ui/ 的路由 | 基线与后续验收 |
|---|---|---|
| Dashboard | ./ | 当时为库存概览，缺 Kubernetes 首页流量面板 #167、#168 |
| Playground | llm/playground | 有模型选择，仍需受控推理联调 #87 |
| Composable MCP | 缺 | 核对 OpenAPI 组合与部署 #150 |
| Tracing | llm/logs | 当时为日志，集群未接遥测 #156–#159 |
| Cost Management | llm/costs | 集群当时为旧月预算，缺完整标签页和状态 #133–#137、#162、#164 |
| Dimensions | 缺 | Scopes、Custom Attributes #100、#101 |
| Virtual Keys | access/api-keys | 集群当时为摘要绑定，缺 Key Set 和一次展示 #141、#142 |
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

## 重放基础导航复测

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
cat "$AGW_SCREENSHOTS"/{standalone,kubernetes}/routes.json
```

Playwright 以 1360 × 1000 打开两个入口，[脚本](../../controller/pkg/enterprise/browser.cjs)自动比较菜单次序和路径。Standalone 14 项，K8s 13 项。此测试中的 TokenReview 身份没有读取维度 ConfigMap 的授权，排除 Dimensions 后两份列表应完全相同。共用网关 ingress、路由 chat、目标 chat-provider 和模型 gpt-4o-mini。Standalone 由本地管理监听器访问，模型别名 team/fast。K8s 使用隔离的 API server、etcd 与测试入口注入的 manager 服务账号，另有可见性测试数据。两者的示例业务数据与授权机制有差异，不能据此认定登录和角色一致。

cost-off 为真实关闭集群成本功能，检查密钥和成本菜单以及 API。denied 为浏览器模拟 runtime 返回 403 的展示测试，不验证服务端身份。测试不调用付费模型。不得对生产环境运行或上传包含凭据的截图。
