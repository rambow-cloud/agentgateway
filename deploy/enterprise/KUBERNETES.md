# Gateway API 与企业 Operator 部署

本节从仓库根目录执行。只在全新的测试命名空间操作。需要 Kubernetes、支持 NetworkPolicy 的 CNI、默认 StorageClass、Helm 3、kubectl、Bash、jq、OpenSSL 和 sha256sum。控制面安装需要管理 CRD、ClusterRole 和 GatewayClass 的权限。集群节点必须能拉取三个相同版本的[发布镜像](README.md)。以下使用 amd64 和已授权拉取的节点，版本为示例。

Kubernetes 模式以命名空间为隔离边界。Operator 权限包括读取该命名空间内的 Secret，请勿与不受信任的业务混用。命名空间内配置权限与流量凭据分开授权。需要组织、工作空间与员工批量管理时，请使用 [Standalone 模式](README.md)。

## 安装控制面

如需与官方企业版 CRD 完整匹配，先阅读[在新集群安装官方 CRD](contracts/README.md#在新集群安装官方-crd)，替换下例中的 agw-crds 安装命令。下例默认使用本地开源 CRD。

先确认当前上下文和集群已有的控制器。已有 Gateway API 或其他团队共用 CRD 时，和集群管理员核对兼容性后再更新。下例对应 go.mod 中的 Gateway API v1.7.0。

```bash
kubectl config current-context
export REGISTRY=ghcr.io/rambow-cloud
export TAG=enterprise-v2026.12.31-rc.1
export CHART_VERSION=2026.12.31-rc.1
export NS=red
export CHART=controller/install/helm
# 使用已发布的 OCI Chart（下方离线预检或本地开发仍使用 $CHART）
kubectl create namespace "$NS"
kubectl apply --server-side -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.0/standard-install.yaml
helm upgrade --install agw-crds "oci://$REGISTRY/charts/agentgateway-crds" --version "$CHART_VERSION" -n agw-system --create-namespace --wait
helm upgrade --install agw "oci://$REGISTRY/charts/agentgateway" --version "$CHART_VERSION" -n agw-system --wait \
  --set-string image.registry="$REGISTRY" --set-string image.tag="$TAG" \
  --set-string controller.image.repository=agentgateway-controller \
  --set-string proxy.image.repository=agentgateway
kubectl wait --for=condition=Accepted gatewayclass/agentgateway --timeout=120s
helm upgrade --install access "oci://$REGISTRY/charts/agentgateway-enterprise" --version "$CHART_VERSION" -n "$NS" --wait --set budgetDimensions.enabled=false \
  --set-string image="$REGISTRY/agentgateway-enterprise:$TAG"
kubectl -n "$NS" get deploy access-access
```

私有仓库可为节点配置凭证，或在 agw-system 与 red 中分别创建拉取凭证。两个控制器的 Helm 命令都支持追加 `--set 'imagePullSecrets[0].name=ghcr'`。代理另需在 [gateway-api.yaml](gateway-api.yaml) 的 spec.deployment.spec.template.spec 下加入 `imagePullSecrets: [{name: ghcr}]`。首次 Helm 安装会创建企业 CRD。后续请先审查并单独升级 `controller/install/helm/agentgateway-enterprise/crds`，再升级控制器。代理版本必须支持策略中使用的预算元数据。

## 准备隔离环境

1. 准备一个独立 PostgreSQL 数据库，向集群开放受限访问。备好两个仅当前用户可读且末尾无换行的文件。第一个文件存放数据库连接 URL，第二个存放供应商 API 密钥。使用密钥管理系统挂载文件。以下命令只传文件路径。
2. 确保 red 的网络策略由 CNI 实施，没有其他策略放通 ingress Pod。清单为单副本、Recreate、2 Gi 持久化用量队列和 ClusterIP。多副本生产部署必须分别配置持久化队列。不要让多个 Pod 并发使用同一目录。

```bash
kubectl -n "$NS" create secret generic chat-runtime --from-file=DATABASE_URL=/secure/pg-url
kubectl -n "$NS" create secret generic chat-provider --from-file=Authorization=/secure/provider-key
kubectl -n "$NS" apply -f deploy/enterprise/gateway-api.yaml
kubectl -n "$NS" get gateway,svc,pvc,pods
kubectl -n "$NS" get networkpolicy isolate-ingress
```

此时还没有 chat 路由。等待 PVC 为 Bound，Gateway 和 Pod 就绪，确认 Service 为 ClusterIP。授权策略与路由都生效之前，不允许入口流量。

## 授权与路由

样例将管理授权授予 Kubernetes 组 gateway-managers。部署前将清单中两处组名换成集群内已核实的专用组，并确认其中的人员可以管理整个命名空间的流量授权。样例的流量主体为 alice，每月预算为 100000 tokens。随机虚拟密钥只用于推理。

```bash
CLIENT_KEY=$(openssl rand -hex 32)
HASH=$(printf '%s' "$CLIENT_KEY" | sha256sum | cut -d' ' -f1)
sed "s/sha256:0\{64\}/sha256:$HASH/" examples/kubernetes-enterprise/resources.yaml | kubectl -n "$NS" apply -f -
deploy/enterprise/attach-route.sh "$NS"
kubectl -n "$NS" get agentgatewaypolicy agw-access-chat -o yaml
kubectl -n "$NS" get httproute chat -o yaml
```

保留当前终端中的 CLIENT_KEY 用于探测，按需保存到密钥管理系统。脚本在挂接 HTTPRoute 前核对网络隔离、策略所有者、目标、Strict 和 Require，挂接后等待 Ready。Ready 表示控制器已接受该代配置。仍需核对数据面的行为。脚本不会开放外部访问。

## 验收

在另一终端执行 `kubectl -n red port-forward service/ingress 18080:8080`。回到保留 CLIENT_KEY 的终端，先执行拒绝探测。未通过时停止，不得放流。允许探测会调用供应商并产生少量费用。

```bash
URL=http://127.0.0.1:18080/v1/chat/completions
BODY='{"model":"gpt-4o-mini","messages":[{"role":"user","content":"ping"}],"max_tokens":8}'
curl -sS -o /dev/null -w '%{http_code}\n' -H 'Content-Type: application/json' -d "$BODY" "$URL"
# 应返回 401 或 403。检查通过后再运行下一条。
curl -fsS -H 'Content-Type: application/json' -H "Authorization: Bearer $CLIENT_KEY" -d "$BODY" "$URL"
```

成功探测应返回模型响应。预算不足返回 429。验证撤权可在测试命名空间中删除 engineers 角色绑定，等待策略调谐，再次使用原密钥应被拒绝。始终保留保护策略，删除策略本身会撤去防护。通过验收后再添加仅允许受信任调用方的 NetworkPolicy 和 TLS 入口。未配置可信入口时保留隔离。

## 启用共用管理界面

按 [Solo 企业版的 UI 部署方式](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/about/architecture/ui-observability/)，控制器只负责调谐。旧版 Operator 的 8080 页面和令牌输入框已移除。新版本默认关闭 UI。升级需使用包含本次更改的镜像和配套 Chart，旧版 enterprise-v0.1.0 不支持这些参数。若原来配置了 tlsSecret 和入口，升级前先准备新后端与登录方式，然后切换入口。

Standalone 和 Kubernetes 共用同一个 React 应用、主导航、登录页和业务路由。两侧均提供 `/api/runtime` 和 `/api/config/resources/{kind}`。Standalone 从文件和 PostgreSQL 读取，集群后端只读有效范围内的 Gateway、HTTPRoute、AgentgatewayBackend 和 AgentgatewayModel，返回清单所需字段。集群策略、绑定和预算仍由 CRD 管理，控制台不会另写一份本地配置。

### 直接连接外部 OIDC

使用包含本功能的镜像。按[官方客户端指南](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/identity-providers/generic-oidc/)创建独立的公开 PKCE 客户端和机密后端客户端。为两个客户端注册 `https://你的域名/callback` 和 `https://你的域名/logout`。HTTPS 入口只接受该主机，保留 Host，向 `https://access-ui.red.svc:443` 转发整个站点并验证证书。将 UI Pod 的 8443 入站限制为入口流量，允许 Pod 访问 Kubernetes API、DNS 以及受信 IdP 的发现、令牌和 JWKS 地址。提前准备覆盖服务名称的 `access-ui-tls`。

官方 [OIDC values 样例](contracts/oidc.yaml)中的变量需先展开。生产环境优先使用已有 Secret，避免将凭据写进 Helm 发布记录。将 `BACKEND_SECRET_FILE` 指向受保护的文件，再设置公开的 `BACKEND_ISSUER`、`FRONTEND_CLIENT_ID` 和 `BACKEND_CLIENT_ID`。以下命令用于首次安装或从默认值启用 UI。升级已有部署时也需传入原有 values，确认没有保留内联的 `ui.backend.oidc.secret`。

使用 Bash、Python 3 和 PyYAML 离线预检。以下命令先检查将要安装的清单。预检通过后才会在集群中创建 Secret 和更新 release。不要使用 `set -x` 或保存含凭据的中间输出。

```bash
set -euo pipefail
secret=(kubectl -n "$NS" create secret generic ui-oidc
  --from-file="clientSecret=${BACKEND_SECRET_FILE:?}")
release=(access "$CHART/agentgateway-enterprise" -n "$NS" --set budgetDimensions.enabled=false
  --set-string image="$REGISTRY/agentgateway-enterprise:$TAG"
  --set ui.enabled=true --set-string tlsSecret=access-ui-tls
  --set-string "ui.kubernetes.watchNamespaces[0]=$NS"
  --set-string ui.oidc.issuer="${BACKEND_ISSUER:?}"
  --set-string ui.oidc.clientId="${FRONTEND_CLIENT_ID:?}"
  --set-string ui.backend.oidc.clientId="${BACKEND_CLIENT_ID:?}"
  --set-string ui.backend.oidc.secretRef=ui-oidc)
{
  helm template "${release[@]}"
  printf '\n---\n'
  "${secret[@]}" --dry-run=client -o yaml
} | python3 deploy/enterprise/contracts/check_oidc.py "$NS"

"${secret[@]}"
helm upgrade --install "${release[@]}" --wait
kubectl -n "$NS" rollout status deploy/access-ui
```

预检仅面向外部 OIDC 生产配置。检查同一命名空间的 UI Deployment、HTTPS issuer、分开的客户端 ID、只读凭据挂载和非空的 Secret.data。标准输入应包含一个 release 及其后端 Secret，支持 v2026.12.2 官方 Chart 和本仓库兼容 Chart 的默认挂载方式。使用已有 Secret 时，改用匹配的 Secret 清单进行预检，跳过创建步骤。若 Helm 已生成内联 Secret，只需传入渲染结果。官方演示模式和本地 TokenReview 会分别给出原因并以非零状态退出。离线检查无法验证 IdP 注册、凭据有效性或运行时权限。

- 打开 `/ui/inventory/routes`，经 SSO 返回原页面。浏览器登录校验 ID token 的 nonce、客户端和主体，按 ID token 声明映射身份。访问令牌必须是同一主体的签名 JWT，受众包含任一客户端 ID 或 `ui.oidc.audience`。管理 API 直接接受 Bearer JWT，按该令牌自身的声明授权。需要更多 scope 时使用 `ui.oidc.additionalScopes` 列表。
- 默认用户字段为 `preferred_username`，组字段为 `Groups`。请在 ID token 及直接调用 API 的令牌中提供对应声明。[官方角色映射](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/about/#role-mapping)直接读取声明，默认表达式需要组列表。若 IdP 发送单个组字符串，改用适配字符串的 CEL 表达式。变更用户字段前先迁移策略、虚拟密钥及预算的归属。coarse 模式没有匹配角色且未设置默认角色时返回 403。
- 外部 IdP 默认使用 coarse 模式。原有管理授权和 TokenReview 不再参与此模式，切换前请核对 IdP 中的 admins、writers 和 readers。原生预算与旧版密钥绑定分别授权。UI 会话仅保存在单副本内存里，最长持续到任一令牌过期。使用外部 Secret 轮换、手动更新 ConfigMap 后执行 `kubectl -n "$NS" rollout restart deploy/access-ui`，用户需要重新登录。后端检查挂载的凭据，签名校验走 JWKS，公开客户端的授权码交换不携带机密。
- **空 issuer 差异**。原版会启动仅供演示的 [autoAuth](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/identity-providers/)。此版本保留旧代理路径，避免现有集群升级时改变认证方式。回退前先恢复代理、TokenReview 及原有授权，确认入口不会绕过代理。
- Standalone 保持 [ui.policies.oidc](contracts/standalone.yaml)，使用独立的回调配置和管理 API 身份验证，不需要集群 Secret。

### 限制 OIDC 控制台的读取范围

**升级前检查**　按[官方 Helm](https://docs.solo.io/agentgateway/kubernetes/latest/reference/helm/agentgateway/)规则，省略 `ui.kubernetes.watchNamespaces` 或传入空列表会让 OIDC 后端读取整个集群的清单。细粒度模式下也会加载所有命名空间的管理授权策略。任何能创建策略的人都能跨空间授予权限。启用前请核实各个空间的策略写入权限。上面的安装命令显式限制为本地空间。旧版 TokenReview 代理仍只在本地运行。

例如使用以下 values 限定范围，将 `ctrl` 替换成真实控制器空间，预先创建各个空间。升级时带上原 OIDC values 与本文件，避免旧参数丢失。切换范围会重建 UI Pod，需重新登录。

```yaml
ui:
  controller:
    namespace: ctrl
  kubernetes:
    watchNamespaces: [team-a, team-b, team-a]
```

安装到 red 时，UI Deployment 的 `WATCH_NAMESPACES` 为 `team-a,team-b,ctrl,red`。每个空间单独授予 UI 服务账号清单读取权限。细粒度模式另外允许监听管理授权策略、更新其 status。流量控制器的凭据和旧资源写权限仍留在原空间。当前直接读取资源，不需要列举 Namespace。官方的 GatewayClass 读取主体是 k8sobjects 采集器，当前不部署该采集器，未将其权限转给 UI。

```bash
SA="system:serviceaccount:$NS:access-ui"
kubectl auth can-i list httproutes.gateway.networking.k8s.io -n team-a --as="$SA"  # yes
kubectl auth can-i list httproutes.gateway.networking.k8s.io -n other --as="$SA"   # no
kubectl auth can-i list secrets -n team-a --as="$SA"                               # no
```

使用有 impersonate 权限的管理员运行检查。管理端 `GET /api/config/resources/traffic.route?namespace=team-a` 可收窄查询，越界返回 403。清单中保留 cluster、namespace、apiVersion、resourceKind 和 uid。授权决策直接读取当前范围内的策略，监听只用于驱动状态回写。此范围不控制预算发现。

### 预检管理员权限、切换与恢复

按[官方管理员示例](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/about/#examples)，先创建管理员策略，再启用 `fine-grained`。全局角色仍控制其他页面。细粒度模式下 HTTPRoute 和原生预算使用单独授权，`global.Admin` 不能绕过它。旧版绑定不具备个人密钥的归属信息，细粒度模式下关闭旧版绑定管理。此流程不会启用尚未接入的 Trace 载荷或自助密钥功能。

1. 保持另一个可信的 kubectl 管理员会话，确认当前 context 和安装空间。登录外部 IdP，核对管理员实际组声明、大小写、`ui.rbac.roleMapping` 和回退后所需的全局角色。以下示例使用安装空间中的[官方示例策略](contracts/samples/admins.yaml)，将 ADMIN_GROUP 设置为已核实的单个组。只给可信管理员授予所有监听空间中的策略写权限。
2. 已安装 CRD 时核对完整 spec 和所有权，避免覆盖。缺少时按[合约验证](contracts/README.md)生成 `AGW_CONTRACTS`，并运行 `kubectl create -f "$AGW_CONTRACTS/crds/EnterpriseAgentgatewayRBACPolicy.json"`。确认没有其他控制器写同一组状态。
3. 在仓库根目录使用 Bash、jq 和用于契约验证的 Python 3、PyYAML。沿用前文的 NS、CHART 和 Helm release。新建策略时使用 create，遇到同名对象就停止并核对，已有策略仅执行检查。预检严格检查此示例的组和无限制管理授权，不能代替 IdP 登录验证，也不用于判断自定义策略是否合法。

```bash
set -euo pipefail
export NS="${NS:?}" ADMIN_GROUP="${ADMIN_GROUP:?}"
POLICY=enterpriseagentgatewayrbacpolicies.enterpriseagentgateway.solo.io
kubectl wait --for=condition=Established "crd/$POLICY"
create_admins() {
  python3 -c 'import json, sys, yaml; print(json.dumps(yaml.safe_load(sys.stdin)))' \
    <deploy/enterprise/contracts/samples/admins.yaml |
    jq --arg ns "$NS" --arg group "$ADMIN_GROUP" \
      '.metadata.namespace = $ns | .spec.principals[0].all[0].values = [$group]' |
    kubectl -n "$NS" create -f -
}
check_admins() {
  kubectl -n "$NS" get "$POLICY/admins" -o json |
    jq -e --arg ns "$NS" --arg group "$ADMIN_GROUP" --arg stage "$1" \
      -f deploy/enterprise/contracts/admin.jq
}
# 首次安装时执行。已有策略请从 check_admins before 开始检查。
create_admins
check_admins before
helm upgrade access "$CHART/agentgateway-enterprise" -n "$NS" --reset-then-reuse-values --wait \
  --set ui.rbac.mode=fine-grained
kubectl -n "$NS" wait --for=condition=Accepted "$POLICY/admins" --timeout=90s
check_admins ready
```

4. 确认策略状态及 Accepted 条件都已观察到当前代。若旧条件仍然存在，检查 UI 日志并等待调谐完成，再重新执行 `check_admins ready`。重新登录，核对管理员和无授权用户的路由列表。已开启 `ui.features.costManagement=true` 时，一并核对预算列表。按 [team-a-routes](contracts/samples/rbac.yaml) 验证空间约束，集群约束匹配 `ui.cluster`。策略被删除、状态过期或被拒绝时不授予权限。修改组后重新登录。
5. 管理员策略误删时，使用保留的 kubectl 会话执行 `create_admins`，重新等待 Accepted 并运行 `check_admins ready`。策略仍在时从受审计的配置修复，保留其他团队策略。必须回退时先限制入口并检查全局角色，避免扩大已有权限。执行以下操作后重新登录，验证无映射的用户不能依靠残留策略继续管理预算。保留 CRD 和策略便于核对及恢复。

```bash
helm upgrade access "$CHART/agentgateway-enterprise" -n "$NS" --reset-then-reuse-values --wait \
  --set ui.rbac.mode=coarse
```

### 成本功能与权限

在 [UI 功能开关](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/setup/) 中，`ui.features.costManagement` 默认关闭。开启后，Reader 可以查看预算，Writer 可以新建、更新或删除 UI 管理的原生预算，Admin 还可查看、新建或删除虚拟密钥绑定。旧版 Budget 的 spec 仍不可变。设置 `ui.features.costManagementWrites=false` 后，预算和密钥保持可读，服务端拒绝所有相关写入。该开关同样约束旧代理下的用户，不能扩大已有权限。

### 保留旧版身份代理

先升级管理授权 CRD，再给需要看清单的组配置 `inventory: list` 及相应原生资源的 `list` 权限，参见[授权样例](../../examples/kubernetes-enterprise/resources.yaml)。Helm 不会自动更新已安装的 CRD。原生 list 权限允许用户通过 kubectl 读取完整对象，请只授权给受信任的组。工作负载凭据应使用 Secret 引用。

```bash
kubectl apply -f "$CHART/agentgateway-enterprise/crds/enterpriseagentgatewayrbacpolicies.yaml"
kubectl -n "$NS" auth can-i list gateways.gateway.networking.k8s.io
kubectl -n "$NS" auth can-i list agentgatewaymodels.agentgateway.dev
```

1. 配置受信任的 OIDC 反向代理。对同一域名的 /ui/ 和 /api/ 强制登录，清除来访请求的 Authorization，在服务端设置 Authorization Bearer 为该用户的短效令牌。集群 TokenReview 必须认可该签发者和受众。将下方 AUDIENCE 设为实际受众，核对 Kubernetes 映射后的组名。禁止用共享服务账号替代登录用户。代理应禁止跨域访问，保留 X-Requested-With 和 If-Match，校验后端证书。
2. 在 red 命名空间中创建名为 access-ui-tls 的 TLS Secret，证书须覆盖 access-ui.red.svc。使用网络策略只允许身份代理连接 UI 的 8443 端口。使用同一版本的镜像升级，保留原有自定义 values。

```bash
AUDIENCE=enterprise.agentgateway.dev
helm upgrade access "$CHART/agentgateway-enterprise" -n "$NS" --reset-then-reuse-values \
  --set-string image="$REGISTRY/agentgateway-enterprise:$TAG" \
  --set ui.enabled=true --set ui.features.costManagement=true \
  --set-string audience="$AUDIENCE" --set-string tlsSecret=access-ui-tls
kubectl -n "$NS" rollout status deployment/access-ui
```

3. 将代理上游设为 https://access-ui.red.svc:443，保留路径。登录后打开 /ui/。确认 Inventory → Policies 中 chat 状态正确，Virtual Keys 中 engineers 为外部只读，Cost Management 中 monthly 的额度正确。普通用户不应看到未授权的菜单。测试中关闭 ui.enabled 后，已部署的网关应继续处理请求。

UI 和 API 由同一服务提供。每次操作检查 TokenReview、SubjectAccessReview 和 EnterpriseAgentgatewayRBACPolicy。管理授权只读。kubectl 或 GitOps 创建的对象只读。UI 创建的对象支持表单管理，修改额度需新建预算再切换引用。虚拟密钥仅提交 SHA-256 摘要。ui.features.costManagement 默认关闭，同时隐藏并禁用虚拟密钥绑定和预算接口，不影响已有策略执行。

按[官方界面](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/explore/)的能力开关和权限模型验收，使用有样例权限的管理账号，开启成本功能。

| 入口 | 验收内容 |
| --- | --- |
| Dashboard、Inventory | 检查四类资源的数量和名称，刷新 `/ui/inventory/models` 仍可访问。样例路由直接使用后端，未创建 AgentgatewayModel 时模型数为 0。无权读取的集合显示 Restricted。 |
| Policies、Virtual Keys、Cost Management | 分别检查 chat、engineers、monthly。关闭成本开关后绑定和预算 API 应拒绝访问。 |
| Playground、Client Setup | 可选设置 Helm 参数 `--set-string ui.playgroundOrigin=https://gateway.example.com`，换成实际推理入口，仅允许 HTTPS 源，可带端口。推理入口须允许来自控制台的浏览器请求。管理 API 继续禁止跨域。使用有模型读取权限的账号及单独的推理凭据。未设置入口时页面会提示配置。 |
| Tracing | 集群后端尚未接入流量日志，页面明确提示未配置，Dashboard 不生成模拟数据。 |
| Users & roles、Settings | 核对命名空间、主体和实际管理授权。组织人员目录依赖 Standalone 的 PostgreSQL，集群授权由 Kubernetes 或 GitOps 维护。本地编辑器位于 Settings。 |

### OIDC 资源清单

以上代理样例保留原来的命名空间和授权范围。使用原生 OIDC 时，升级同一 Helm release 以更新清单只读权限。按[官方 CRD 契约](contracts/README.md)检查两个 API 组。登录具有 global.Reader 的账号，打开 Policies，按名称搜索。使用以下命令核实同名对象的来源、命名空间和状态。

```bash
kubectl -n "$NS" get agentgatewaypolicies.agentgateway.dev
kubectl -n "$NS" get enterpriseagentgatewaypolicies.enterpriseagentgateway.solo.io
```

策略详情可跳转到有权查看且实际存在的 Gateway、HTTPRoute、Service、AgentgatewayBackend 和 EnterpriseAgentgatewayBackend。没有独立清单授权的类型（如 GRPCRoute、ListenerSet、InferencePool）不提供跳转。细粒度模式按对象授权 HTTPRoute，隐藏未授权的引用和无法逐项鉴权的路由选择器。JSON Viewer 仅给出脱敏投影，省略凭据、导入名称、描述、原始条件消息和策略参数值。控制器的 StatusSummary 表示未解析的附着目标，列表用 Partial 区分同时包含成功和失败目标的策略。

### OIDC Playground

与[官方请求路径](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/about/architecture/ui-observability/)一致，原生 OIDC 的请求经 UI 后端发往 Gateway 监听器。当前版本要求管理员把 `ui.playgroundOrigin` 设为单个受信任的 HTTPS 监听器源（如 `https://gateway.example.com`），从 UI Pod 验证 DNS、出口策略和服务证书。仅在路由共用此监听器且 watchNamespaces 覆盖其全部路由时开启。共用路径发生冲突或无法完整读取时，不允许转发。入口需执行数据面鉴权，控制台的查看权限不能替代推理授权。代理、日志和追踪系统不得采集推理请求正文及 `X-Inference-Key`。前置代理应关闭流缓冲并配置足够的超时。

在 [Routes 详情](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/explore/#routes) 选择 Playground，可直接打开唯一可测试的聊天路径或 MCP 路由。多个聊天路径请在 Playground 列表中选择。刷新会核对仍可见的资源 UID 和版本，已删除或变更的目标需要重新选择。浏览器地址不保存令牌，刷新后需要重新连接。此入口要求集群路由测试已启用且账号有权使用 Playground。

打开 Playground，选择已接纳并解析引用的 HTTPRoute。当前支持无附加头和查询匹配的 POST 字面路径，PathPrefix 如 `/openai` 会请求 `/openai/v1/chat/completions`，Exact 必须为完整聊天路径。输入独立推理令牌后点击 Connect。该步骤仅复验路由授权和版本，Send request 才会访问监听器。请求上限 1 MiB，时限 90 秒。切换路由或入口后重新连接。浏览器无需向推理网关跨域请求。旧代理模式仍使用上表的公开入口方式。

### Composable MCP 和交互授权

在 Kubernetes 模式使用 [Composable MCP](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/composable/#ui) 时，先确认集群已安装兼容版本的企业 CRD 和支持组合工具的代理。向导不会安装控制器或写入集群。

1. 用 HTTPS 或 localhost 访问控制台，选择 Composable MCP，导入 [Petstore 示例](../../ui/tests/composable/petstore.json)，勾选操作，下载两份 Backend 所在的 YAML 文件。
2. 审核上游和工具范围，先运行 `kubectl apply --dry-run=server -f petstore.yaml`，确认后再运行 `kubectl apply -f petstore.yaml`。向导检测两个 Backend 的完整 spec，准入控制器改写 spec 可能影响匹配。
3. 选择 Gateway，下载包含 HTTPRoute 和 AgentgatewayPolicy 的文件。上线前收窄 CORS 允许的来源、方法、请求头。跨命名空间的引用还需要目标空间授权。审核后用同样方式应用文件。
4. 路由获得 Accepted 和 ResolvedRefs 后选择 Continue，进入现有 Playground。使用独立的路由令牌连接。只有单条规则、单个明确路径、无额外过滤器且仅指向一个企业 MCP 后端的路由可调用。资源版本变化后重新选择路由。

[GitHub 交互授权示例](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/elicitation/interactive/github/)使用 `spec.mcp` 和单独的企业策略。与 Composable MCP 的 `spec.entMcp` 共用 Playground。官方已[弃用交互模式](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/elicitation/overview/)，新接入时请先核对 Connectors 的适用条件和实现进度。使用前按[官方说明](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/elicitation/interactive/setup/)准备带有 STS 的控制面、支持交互授权的企业 UI、GitHub OAuth 应用及跨空间 Gateway 监听器。本仓验证清单准入、首次授权提示及模拟批准后的手动重试，尚未提供 STS 的待办、授权回调及删除页面。请把 OAuth 回调和 CALLBACK_URL 指向实际提供 Elicitations 页的可信 UI。

在仓库根目录执行以下准入检查。预先创建 `interactive-elicitation` 命名空间及其中的 `github-oauth-client` Secret，密钥字段为 `client_secret`。示例使用官方本地回调地址，部署前替换为已登记的地址。

```sh
: "${GITHUB_CLIENT_ID:?set the public GitHub OAuth client ID}"
export GITHUB_CLIENT_ID
envsubst '${GITHUB_CLIENT_ID}' < deploy/enterprise/interactive-elicitation.yaml |
  kubectl apply --dry-run=server -f -
```

在兼容的集群应用清单后，从 Playground 选择 github-interactive。首次连接收到授权提示时，用与路由令牌相同的身份打开受信 UI 的 Elicitations，确认资源是 `interactive-elicitation/github-mcp`。等待授权完成后[手动重试](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/elicitation/interactive/github/#retry-the-mcp-request)。再次点击 Connect 创建新会话，选择 get_me 后点击 Run Tool。Playground 不会自动跳转或重放请求。受管路由使用 MCP `2025-03-26`，初始化响应中的协议版本必须匹配。后续请求携带 `MCP-Protocol-Version`，有会话 ID 时还会携带 `Mcp-Session-Id`。不要把路由令牌、回调参数或上游密钥贴到 Issue。

### 界面截图

[M12 菜单差异、双模式截图与复现步骤](UI-AUDIT.md)

以下截图使用相同的生产构建和 Chromium 窗口。Standalone 使用临时 PostgreSQL 和配置文件，集群测试使用 kube-apiserver、etcd 与演示资源，测试程序模拟身份代理。

| 页面 | Standalone | Kubernetes |
| --- | --- | --- |
| Dashboard | [打开](screenshots/standalone/dashboard.png) | [打开](screenshots/kubernetes/dashboard.png) |
| Models | [打开](screenshots/standalone/models.png) | [打开](screenshots/kubernetes/models.png) |
| Playground | [打开](screenshots/standalone/playground.png) | [打开](screenshots/kubernetes/playground.png) |

[策略状态](screenshots/policies.png) · [虚拟密钥绑定](screenshots/virtual-keys.png) · [预算列表](screenshots/budgets.png) · [创建预算](screenshots/budget-editor.png) · [管理授权](screenshots/access.png)

## 常见故障

- **策略一直未就绪**。检查 `kubectl -n red logs deployment/access-access`、同名 chat 路由、生成的 agw-access-chat 策略和原生控制器状态。已有同名 Secret 或策略时控制器拒绝接管，先排查归属。
- **代理启动失败**。核对镜像标签、Secret 文件末尾换行、PostgreSQL 连接、PVC 权限、fsGroup 10101 和 StorageClass。查看生成的 ConfigMap，确认 rawConfig 中的 metering 已投影。
- **管理界面 403**。检查令牌过期时间、audience、用户和组映射、RoleBinding 与企业管理授权是否一致。访问审计时不要打印令牌。
- **升级或失联**。暂停发布，保留运行中的代理，参照[运维手册](../../examples/standalone-rbac/OPERATIONS.md)核对 xDS 确认、账本和撤权。只做清单校验时，可在本地 Dex 运行且测试集群已安装全部 CRD 后使用 `KUBE_CHECK_NAMESPACE=red deploy/enterprise/check.sh` 做服务端 dry-run。

## 自动验收

从仓库根目录运行 `deploy/enterprise/images.sh build` 后，执行 `deploy/enterprise/kind.sh`。需要 Linux、Docker、Go（通过 tools/kind 运行固定版本的 kind）、Helm、kubectl 和上文所列命令行工具。使用自定义镜像时，两步使用相同的 `IMAGE_PREFIX` 与 `IMAGE_TAG`。集群镜像、PostgreSQL 和 Python 测试服务需要联网拉取。

脚本创建独立 kubeconfig 和临时单节点集群，加载三个待测镜像，安装原生与企业控制器。先验证默认关闭 UI、启用后的 HTTPS 路径、服务账号权限和匿名访问拒绝，再通过真实 Gateway、PVC 和本地模拟供应商验证未知密钥拒绝、有效密钥调用、撤权拒绝及 PostgreSQL 账本归属。退出时删除该测试集群。该测试通过回环端口转发访问代理，不验证生产 CNI 的隔离效果或多节点容灾。

### 双网关故障演练

`deploy/enterprise/kind.sh` 只在新建的临时集群中执行。它为同一个 HTTPRoute 添加第二个 Gateway，分别分配 metering.gateway、持久卷和拒绝外部入站的网络策略。每个 Deployment 始终只有一个 Pod，升级使用 Recreate。不要让多个写入进程共享 outbox。

1. 两个入口分别验证无效凭据被拒和正常请求计量。每次成功请求由模拟供应商返回 110 tokens。
2. 暂停入账，两个入口继续接收请求。核对各自挂载的 PVC，替换第二个 Pod 并核对新 UID 和原卷，恢复入账后检查每个入口累计 220 tokens，确认重放没有丢单或重复。
3. 停止原生控制器和企业 Operator，保持 Kubernetes API 与数据库在线。检查已下发的授权仍然生效。控制器离线期间新撤权不能保证实时传播，紧急情况请先在入口阻断流量。
4. 重启两个控制器，重新验证第二个入口能发起请求，检查两个入口各累计 330 tokens。撤销角色，等待原生策略的两个 Gateway 祖先均观察到拒绝规则的新版本，再确认两端均拒绝原凭据。Operator 的 MissingRoleBinding 只表示已作出撤权决定，断连重试期间仍有旧权限生效窗口。紧急撤权先隔离入口，直到各入口实测拒绝后再放流。

生产部署还需跨故障域调度、支持重新挂载的独立卷和上游健康检查。使用客户集群的故障切换与存储恢复指标单独验收。单节点 kind 无法验证节点或可用区故障。

## 预算维度与网关覆盖

[官方维度](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/#dimensions)由控制面所在命名空间的 `agentgateway-enterprise-budget-dimensions` ConfigMap 提供。只把写权限授予可信管理员。默认层级为 group、user，附加属性为 virtualKey。model 和 provider 由代理提供。不要在控制面命名空间创建与这个 ConfigMap 同名的 Gateway。

企业 Chart 和控制面同命名空间时，直接用 `budgetDimensions.config` 配置。上面的分离部署示例把控制面放在 agw-system，Operator 放在 red。其中 red 的 Helm 命令使用 `--set budgetDimensions.enabled=false`，另在控制面单独应用下面的清单。其他命名空间的同名对象不能修改系统默认值。

```bash
cat > dimensions-values.yaml <<'YAML'
budgetDimensions:
  config:
    attributes:
    - id: virtualKey
      expression: apiKey.id
      displayName: Virtual Key
    - id: costCenter
      expression: jwt.costCenter
      displayName: Cost Center
YAML
helm template access "$CHART/agentgateway-enterprise" -n agw-system \
  --set-string image="$REGISTRY/agentgateway-enterprise:$TAG" \
  --show-only templates/budget-dimensions-configmap.yaml \
  -f dimensions-values.yaml | kubectl apply -f -
kubectl -n agw-system get cm agentgateway-enterprise-budget-dimensions -o yaml
kubectl -n "$NS" get cm ingress -o go-template='{{index .data "config.yaml"}}' | yq '.config.standardAttributes'
```

使用本仓库构建的控制器和代理。列表会整段替换，因此示例保留 virtualKey。控制器将表达式合入每个托管网关的 config.yaml。网关参数 `spec.rawConfig.config.standardAttributes.user: jwt.email` 仅覆盖 user。单独修改系统维度不改变 Pod 模板校验和，等待 kubelet 刷新挂载文件，代理会重新解析。同一 ConfigMap 更新时，语法错误会记录诊断并保留进程内上次有效的维度。冷启动或删除重建时，若存在维度配置但从未读取到有效版本，会暂停下发并报告 DeploymentFailed，修复后恢复。检查网关配置并验证实际流量后再启用依赖新字段的策略。分离安装时 Helm 不负责删除单独应用的清单。

要核对各副本生效的表达式，先记录源 ConfigMap 的版本，再比较网关渲染结果和每个代理最近一次成功加载的摘要。两个 ConfigMap 的 resourceVersion 各自独立。以下操作需要 Python 3、PyYAML 和 jq。在单独终端运行 `kubectl -n "$NS" port-forward pod/"$POD" 15000:15000`，管理端口仅供本机使用，不要公开或保存完整配置转储。

```bash
kubectl -n agw-system get cm agentgateway-enterprise-budget-dimensions -o jsonpath='{.metadata.resourceVersion}{"\n"}'
applied=$(curl -fsS http://127.0.0.1:15000/config_dump | jq -er .standardAttributesRevision) &&
  kubectl -n "$NS" get cm ingress -o json |
  python3 deploy/enterprise/contracts/attributes.py --applied "$applied"
```

摘要使用按键排序的紧凑 UTF-8 JSON 对象 `config.standardAttributes` 计算 SHA-256。工具还原控制器转义的 `$$`，遇到自定义环境变量引用会退出。未配置该对象时代理不报告摘要。若持续不匹配，依次检查网关参数覆盖、挂载刷新和对应 Pod 的重载错误。如果监听端口冲突，释放端口后需再次触发配置重载。摘要一致只确认该映射已加载，不能证明请求提供了所需声明。

Standalone 直接在配置文件的 `config.standardAttributes` 下设置 `costCenter: jwt.costCenter`，详见[官方标准属性](https://docs.solo.io/agentgateway/standalone/latest/documentation/configuration/security/authorization/role-based/about/)。它有自己的默认身份解析顺序。

## 使用企业策略认证虚拟密钥

已启用 PostgreSQL 或 RLS 预算控制器的 Gateway 可直接使用 [企业策略样例](contracts/samples/policy.yaml) 中的 `traffic.apiKeyAuthentication`。先按[官方预算设置](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/)准备密钥，为实际部署生成独立随机值，不要使用文档中的演示密钥。仅将专用 Opaque Secret 标记为 `agentgateway.solo.io/virtual-key-set: demo`。Secret 名可以是 llm-api-keys，标签值必须匹配策略的 secretSelector。策略和 Secret 必须在同一个命名空间，跨命名空间预算发现不扩大密钥搜索范围。

每个条目单独保存一份包含 key 和 metadata 的 JSON。metadata.id、user、group 分别标识虚拟密钥、用户和组。控制器将原始值转换成摘要再下发到代理，Secret 本身仍需使用 Kubernetes RBAC 和静态加密保护。移除条目或移除匹配标签会触发重新下发。Strict 模式下零匹配时，原有凭据应返回 401。维度配置故障不会关闭密钥认证。此处说明预算插件支持的 Gateway、HTTPRoute 目标。

### 键集的权限范围

开启 OIDC 与 `ui.features.costManagement` 后，UI 服务账号需要在监听范围内列举 Secret。允许写入时还需要 get、create、update。删除单个密钥只更新 data，不删除整个 Secret。Kubernetes RBAC 无法限制 Secret 标签，list 可以读取全部数据。生产环境请显式设置 `ui.kubernetes.watchNamespaces`，仅纳入受信任的专用命名空间。Chart 会同时加入 UI 和已指定的控制器命名空间。留空意味着整个集群。不要把 UI 服务账号交给终端用户。

[官方权限](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/about/)规定粗粒度仅 global.Admin 管理密钥。细粒度按用户归属与 agentgateway:virtual-keys 授权判断，global.Admin 不自动越权。本实现对内建本人签发增加保护。仅允许本人 user 与已验证 IdP 组中的 group，不接受额外身份字段。由于 virtualKey 角色在全局生效，服务器在本人输入的 ID 前追加由 OIDC 主体、用户名、命名空间和键集确定的 self- 前缀。请使用签发响应中完整的 id 来配置预算。该前缀保留给自助签发。代其他用户签发需要显式 manage 授权。自定义元数据由签发人填写，不应用作高权限授权凭据。

仅管理带有上述非空标签、类型为 Opaque 的键集。新建时标签值取 Secret 名称，已有 Secret 的标签保持不变。请让 Secret 中的数据项名称与 metadata.id 一致。新密钥只在成功响应中返回一次，勿记录响应体或将明文放进截图。遗失后撤销并重新签发。GitOps、受控和不可变 Secret 只读。

## 安装多条目预算 CRD

新安装的企业 Chart 同时携带 [Solo v2026.12.2 多条目预算](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/) 与现有单额度资源。两者使用不同 API 组。始终用完整资源名，避免 kubectl 选择错误的同名 Kind。Helm 升级不会更新 crds 目录中的对象。在现有集群先核对版本和所有者，不要覆盖其他控制器管理的 CRD。

```bash
budget=enterpriseagentgatewaybudgets.enterpriseagentgateway.solo.io
kubectl get crd "$budget"
# 仅在返回 NotFound 时安装
kubectl create -f controller/install/helm/agentgateway-enterprise/crds/enterpriseagentgateway.solo.io_enterpriseagentgatewaybudgets.yaml
kubectl wait --for=condition=Established crd/"$budget" --timeout=60s
# 指定一个已有的测试命名空间进行校验
sed "s/namespace: agentgateway-system/namespace: $NS/" deploy/enterprise/contracts/samples/budget.yaml |
  kubectl apply --server-side --dry-run=server --validate=strict -f -
kubectl get "$budget" -n "$NS" -o yaml
```

[契约测试](contracts/README.md)逐字段核对安装对象与上游 Chart，在临时 API Server 创建、修改预算并重启回读。此步骤只提供存储和校验。已有的 enterprise.agentgateway.dev 执行链不会读取这个组。请保留旧预算，在验证策略挂载、扣费与超额行为后再迁移。

### 按当前用户查询预算

在开启 `ui.features.costManagement` 的 OIDC 安装中，登录后读取 `GET /api/config/resources/llm.budget?namespace=team-a`。省略 namespace 会读取监听范围内的预算。资源字段 `value.budgets` 只包含可见条目。外层 partial 表示部分命名空间或授权来源不可用，单个资源的 partial 表示仅获部分访问权。两者都不能作为完整清单用于迁移。

按[官方细粒度权限](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/about/#default-access)，本人或本组匹配的条目默认可读。条目同时指定 user 和 group 时必须同时满足。整份预算还要求对全部条目有读取权限。仅能读部分条目的用户不能看到其他条目、批注、状态或版本。通知地址和请求头可能含凭据，只有完整授权且可由 UI 管理的资源才返回通知配置。

### 在 Budgets 中查看执行用量

[官方仪表盘](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/dashboard/#budgets)将执行状态和用量分开。执行状态来自当前代的 Enforced 条件，执行计数仍由网关和 PostgreSQL 管理。在已有的 OIDC 配置上添加以下值，使用外部 ClickHouse 的原生 TLS 端口。

```yaml
ui:
  features:
    costManagement: true
  backend:
    clickhouse:
      generateConfig: false
      secretRef: analytics
      maxOpenConns: 32
      maxIdleConns: 16
```

在 UI 所在命名空间预建 analytics Secret，键为 address（主机名）、port（例如 9440）、database、username、password 和 tls（字符串 "true"）。私有 CA 可增加 ca.crt（PEM）。账户只需目标库的 otel_logs_json 表的 SELECT 权限。外部 Secret 轮换后重启 UI Deployment。若使用图表生成的 Secret，设置 generateConfig 为 true，清空 secretRef，配置 ui.backend.clickhouse 下的 database、username、password，以及 ui.clickhouse.external 下的 enabled、address、port、tls.enabled 和可选 tls.ca。不要在生产中使用默认凭据。

此图表不安装 ClickHouse、采集器或迁移表。请在网关上启用 OTLP 访问日志，将其送到可信的 OpenTelemetry Collector。确保导出至 otel_logs_json 的 Timestamp 为 DateTime64(9)，ResourceAttributes 和 LogAttributes 为 JSON 或 Map(String,String)。采集端须覆盖资源属性 cluster_name 为 ui.cluster 的值，只接收本集群受信网关的日志，保留日志属性 agw.ai.budgets.charges。该属性是本项目内部的结算记录格式，官方没有公开日志关联协议。避免采样，并保证日志保留期覆盖最长预算周期。采集延迟、丢失或保留期过短会使显示值偏低，不影响网关执行。

只有完整可读、已执行的预算才按当前窗口查询。按结算事件去重，通配主体展示单个主体的最高用量和已观测的主体数，避免合并独立限额。此聚合规则为本项目选择。entryUsage 在配置外返回，observed 表示条目最近一笔结算的毫秒时间戳。无记录或无权时不推测用量，查询失败只返回 usageUnavailable 标记。用量缺失时先检查采集端集群名、表结构和日志属性。

### 写入原生预算

OIDC 安装还需开启 `ui.features.costManagementWrites`。通过 UI 服务写入时携带 `X-Requested-With: agentgateway`。例如，向 `/api/config/resources/llm.budget/team-budgets?cluster=mgmt-cluster&namespace=team-a` 发送请求。cluster 使用列表返回的集群名。请求体为 `{"value":{"budgets":[...]}}`，value 直接取自[示例](contracts/samples/budget.yaml)的 spec。

- 创建时使用 PUT 和 `If-None-Match: *`。
- 替换时使用 PUT 和 `If-Match`，值为列表返回的原始 resourceVersion。删除使用 DELETE 和同一版本条件，无需请求体。
- 返回 409 时重新读取后核对变更。缺少版本条件返回 428，CRD 校验失败返回 422。

仅可修改 UI 管理的对象。细粒度模式逐条检查当前预算和新预算的管理权限及条目可见性。只要有一条不满足条件，就拒绝整次写入。通过 GitOps 创建的对象请继续在原配置源修改。

### 安装原生预算策略类型

新安装包含 `enterpriseagentgatewaypolicies.enterpriseagentgateway.solo.io` 的完整上游定义。升级前与预算 CRD 一样先检查现有版本，只在未安装时执行下列命令。请勿用旧分组的同名 Kind 替换它。

```bash
kubectl create -f controller/install/helm/agentgateway-enterprise/crds/enterpriseagentgateway.solo.io_enterpriseagentgatewaypolicies.yaml
kubectl wait --for=condition=Established crd/enterpriseagentgatewaypolicies.enterpriseagentgateway.solo.io --timeout=60s
sed "s/namespace: agentgateway-system/namespace: $NS/" deploy/enterprise/contracts/samples/policy.yaml |
  kubectl apply --server-side --dry-run=server --validate=strict -f -
```

[原生示例](contracts/samples/policy.yaml)在 HTTPRoute 上显式设置空对象 `spec.traffic.entBudgetEnforcement: {}`。省略该字段表示没有配置预算执行。targetRefs 与 targetSelectors 必须二选一。默认发现策略所在命名空间的预算，Selector 只包含匹配项，All 覆盖所有命名空间。参见[跨命名空间发现](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/customize/)。成功保存仅证明 API Server 接受了策略。请勿据此认定网关已执行扣费。

## 原生预算策略挂载和跨空间发现

使用 PostgreSQL 时，先安装 Gateway API、GatewayClass 和上文企业 CRD，再按下文配置 `budgets.backend=postgres`。控制面会自动下发预算并由选举出的主副本写入策略和预算状态。每个集群仅使用一个负责原生预算状态的控制面。升级前若已安装旧的独立发现控制器，先用 `kubectl delete -f deploy/enterprise/budget-controller.yaml` 卸载，避免两个组件反复覆盖同一状态。

使用默认 `budgets.backend=rls` 时，Helm 在安装或升级时检测 EnterpriseAgentgatewayBudget 和 EnterpriseAgentgatewayPolicy 两个 API，均已安装才授予预算与策略状态写权限并启用控制面状态更新。先装 CRD 后升级控制面。离线渲染时为 helm template 同时指定 `--api-versions enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgatewayBudget` 和 `--api-versions enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgatewayPolicy`。旧发现控制器必须在升级前停用。

按[官方排障表](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/troubleshoot/)检查预算。rls 只对策略选中的预算给出 BackendDeprecated，不能处理 onUnresolvedSubject 为 Block 的条目和日历对齐窗口。切换至 postgres 后，控制面清除 BackendDeprecated，重新校验当前代并保留其他控制器状态。新安装建议使用 postgres。

在 RLS 集群中先安装同一官方 CRD 包的 `ratelimit.solo.io/v1alpha1` RateLimitConfig，再升级控制面。离线渲染时另加 `--api-versions ratelimit.solo.io/v1alpha1/RateLimitConfig`。只有 RLS 且三种 API 均存在时，Helm 为控制面授予 RateLimitConfig 的 list、watch、create、update。没有 delete 或 status 写权限。

控制面为被选中的有效预算在预算所在空间维护一份 `agw-budget-<名称>-<哈希>`。按[官方样例](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/setup/)检查名称、ownerReferences、spec.raw 及 status.observedGeneration。生成名称使用 namespace/name 的 SHA-256 前八位，长名称按 63 字符截断。切到 PostgreSQL 后保留已有对象以支持滚动升级，删除所属预算时由集群垃圾回收器清理。

[限流资源格式](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/security/rate-limit/global/)公开了描述符结构，预算的内部映射没有公开。本项目将固定窗口条目按单位和名称分组，保留整数美元或 Token 上限，按键名排序嵌套主体，通配维度省略 value。日历窗口不生成描述符。控制面显示 RateLimitConfigNotApplied、RateLimitConfigPending 或 RateLimitConfigRejected。未配置代理投递或包含 RLS 无法执行的条目时检查 EnforcementUnavailable。Degrade 和日历窗口不下发给 RLS。支持的固定窗口仍独立生效。详见[旧版 RLS 部署和迁移演练](BUDGET-ROLLOUT.md)。

只有在未启用以上任一控制面状态更新、需要单独验证策略挂载时才部署以下[发现控制器](budget-controller.yaml)。使用独立 ServiceAccount 读取集群内的 Namespace、GatewayClass、Gateway、HTTPRoute、EnterpriseAgentgatewayPolicy 和 EnterpriseAgentgatewayBudget，只可更新策略状态，无 Secret 权限。保留原有按空间安装的 Operator 和 UI 权限。先检查集群级权限，再执行以下命令。

```sh
sed "s|agentgateway-enterprise:local|$REGISTRY/agentgateway-enterprise:$TAG|" deploy/enterprise/budget-controller.yaml | kubectl apply -f -
kubectl -n agw-system rollout status deploy/agw-budget-controller
kubectl get enterpriseagentgatewaypolicies.enterpriseagentgateway.solo.io -A -o json | jq '.items[] | {name:.metadata.name, namespace:.metadata.namespace, ancestors:.status.ancestors}'
```

按[官方示例](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/customize/)配置 `spec.traffic.entBudgetEnforcement`。省略该字段会撤回预算挂载，空对象启用同空间发现。`discovery.namespaces.from` 可取 Same、Selector、All。Selector 只发现匹配标签的空间，策略自身所在空间也必须匹配。UI 的 watchNamespaces 不影响发现。

在 `status.ancestors` 中查找 `agentgateway.dev/budget-controller`。未解析目标会产生 StatusSummary 和 Attached=False。Attached=True 仅说明目标已解析。独立发现控制器不下发预算。启用 PostgreSQL 时同时检查下列预算状态和实际请求。

```sh
kubectl get enterpriseagentgatewaybudgets.enterpriseagentgateway.solo.io -A -o json | jq '.items[] | {namespace:.metadata.namespace, name:.metadata.name, generation:.metadata.generation, conditions:.status.conditions}'
```

只使用 observedGeneration 与当前 generation 相同的条件。[官方排障说明](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/troubleshoot/)中 `Enforced=True` 表示有效预算已被策略选中。仍需检查每个代理的数据库日志并实测超额请求。`NotReferenced` 时检查策略目标和命名空间选择器。`DimensionsConfigNotFound` 或 `DimensionsConfigInvalid` 时修复控制面命名空间内的 `agentgateway-enterprise-budget-dimensions`，此时代理暂不执行预算。未知维度会让整份预算被忽略，检查 `EnforcementUnavailable` 和策略的 `PartiallyValid`。跨空间时只在预算侧展示具体条目和维度。未知日历时区会触发 `Accepted=True/PartiallyValid` 并按 UTC 执行，修正后新时区从零计数。

[创建预算](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/setup/#solo-ui)前，OIDC 控制台可用 GET `/api/config/budget-namespaces` 查询可选空间。在启用 costManagement 和 costManagementWrites 时，UI 账户仅按 watchNamespaces 中的名称 get Namespace（含控制器和发布空间）。监听全集群时才授予 list。返回的 covered 表示监听范围内有策略在当前代已挂载并通过 Same、Selector 或 All 发现该空间。外部空间的策略不可见，需将策略所在空间也纳入监听范围。partial 表示查询不完整。该接口不返回标签、网关或策略内容。命名空间候选只检查管理授权中的空间条件，保存时还会按条目名称、主体和当前授权重新校验。

[官方说明](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/dashboard/)规定每日参考汇率及美元存储，未指定服务商。本实现选用[欧洲央行日汇率](https://www.ecb.europa.eu/stats/eurofxref/eurofxref-daily.xml)。OIDC 控制台启用 costManagement 后，用户请求 `GET /api/costs/reference-rates` 时后端按需访问该固定 HTTPS 地址。只发送公共文件请求，不转发登录信息或预算数据。每个进程缓存成功结果一小时，失败后等待一分钟再取。七天以上的报价会被拒绝。集群禁止公网访问时可继续使用美元和 Tokens。请按本地策略决定是否允许 UI 后端访问 www.ecb.europa.eu 的 443 端口。

## 通过管理 API 维护预算维度

开启 OIDC 和 `ui.features.costManagement`。如果 UI 与控制面部署在不同的空间，将 `ui.controller.namespace` 设置为控制面所在的空间，并确认其中存在 `agentgateway-enterprise-budget-dimensions` ConfigMap。UI 服务账号仅对这个维度 ConfigMap 获得 get 权限，打开 `ui.features.costManagementWrites` 时额外授予 update。应用按[全局角色](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/about/)控制访问。

- Reader、Writer 和 Admin 均可请求 `GET /api/config/dimensions`，返回 `value`、`resourceVersion` 和 `editable`。
- Writer 或 Admin 将修改后的完整 `value` 对象作为 JSON 请求体，发送 `PUT /api/config/dimensions?dryRun=All` 预检。请求头包含 `If-Match`（读取时的 resourceVersion）及 `X-Requested-With: agentgateway`。确认后去掉查询参数再次发送。内容与 [budgetDimensions.config](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/customize/#custom-dimensions) 相同。
- 遇到 412 应重新加载并核对差异。删除维度前检查集群内预算、流量角色绑定和管理授权中的引用，引用存在返回 409。限制 watchNamespaces 时无法完整检查引用，API 拒绝删除。引用检查和 ConfigMap 提交是两次不同的操作，避免同时变更依赖资源。
- 预检覆盖字段、标识符、CEL 语法和 API Server 接纳。保存返回的版本属于 ConfigMap。请另外核对代理日志和实际请求结果，当前接口无法证明代理已经采用该版本。Helm 升级前须将更改同步到 values 文件。

## 集群流量角色的状态检查

[流量角色](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/security/authorization/role-based/about/#status)使用集群级 EnterpriseAgentgatewayRoleBinding。新装 Chart 已包含定义，已有集群按[契约检查](contracts/README.md)核对并补装缺少的 CRD。确认集群上没有其他控制器在维护同一资源的 Accepted 状态。将下面的 NS 设为维度 ConfigMap 所在的控制面 Namespace。

```sh
NS=agw-system
kubectl wait --for=condition=Established crd/enterpriseagentgatewayrolebindings.enterpriseagentgateway.solo.io --timeout=60s
kubectl -n "$NS" get configmap agentgateway-enterprise-budget-dimensions
sed -e "s|agentgateway-enterprise:local|$REGISTRY/agentgateway-enterprise:$TAG|" -e "s/namespace: agw-system/namespace: $NS/g" deploy/enterprise/role-controller.yaml | kubectl apply -f -
kubectl -n "$NS" rollout status deployment/agw-role-controller
kubectl get enterpriseagentgatewayrolebindings.enterpriseagentgateway.solo.io -o json | jq '.items[] | {name:.metadata.name, generation:.metadata.generation, conditions:.status.conditions}'
```

每个集群只安装一份[角色控制器](role-controller.yaml)。它跨空间监听原生策略、集群流量角色及指定的维度 ConfigMap，仅能写入两类原生资源的 status，无 Secret 权限。比较 Accepted 的 observedGeneration 和资源 generation。Valid 表示全部主体有效，PartiallyValid 时检查 message 中的主体下标。UnknownDimension 表示没有可用主体，请核对维度名。InvalidSubject 表示主体缺少维度或值列表。DimensionsConfigInvalid 时检查 dimensions.yaml 和 CEL 语法。修复后会自动重新检查。

策略所有者可在本空间检查显式引用的角色。角色控制器在 status.ancestors 中维护一条 StatusSummary，保留其他控制器的记录。若 16 个位置均被占用，则不覆盖现有记录。

```sh
kubectl -n red get enterpriseagentgatewaypolicies.enterpriseagentgateway.solo.io -o json |
  jq '.items[] | {name:.metadata.name, generation:.metadata.generation, roles:[.status.ancestors[]? | select(.controllerName=="agentgateway.dev/role-controller") | .conditions[] | select(.type=="AuthorizationValid")]}'
```

按[官方状态说明](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/security/authorization/role-based/about/#status)，Valid 表示 roles.anyOf 中每个名称都至少出现在一条绑定中。即使绑定的 Accepted 为 False，名称依旧存在。RoleNotBound 列出未绑定的角色。三种 authorization 位置均参与检查，直接调用 ent.has_role 的 CEL 不参与。此状态不公布调用方、组成员或密钥。

此检查覆盖主体与维度配置的引用关系。代理授权还需验证角色下发、调用方身份和绑定的策略。卸载检查器可运行以下命令。保留的状态将停止刷新。

```sh
sed "s/namespace: agw-system/namespace: $NS/g" deploy/enterprise/role-controller.yaml | kubectl delete -f -
```

## 下发流量角色到代理

先安装上文的集群级角色和策略 CRD、控制面共享维度 ConfigMap，并升级所有代理到包含 TrafficRoleBindings 的同版镜像。旧代理会忽略 xDS 扩展字段。混合版本期间不要开放依赖角色授权的路由，尤其是 Deny 策略。使用[官方流量角色配置](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/security/authorization/role-based/about/)，为目标路由另行配置严格身份验证。

在本仓库的基础控制面 Chart 启用以下开关。它会启用原生授权和企业后端监听及对应的 list/watch 权限，不改变官方策略、绑定或维度 YAML。下例沿用前面的 release 名和控制面 Namespace。自管 RBAC 时需给该控制器补充对 enterpriseagentgateway.solo.io 组下 enterpriseagentgatewayrolebindings、enterpriseagentgatewaypolicies 和 enterpriseagentgatewaybackends 的 list、watch 权限。

```bash
helm upgrade agw controller/install/helm/agentgateway -n agw-system --reuse-values --wait \
  --set-string controller.extraEnv.AGW_ENABLE_TRAFFIC_ROLES=true
kubectl -n agw-system get configmap agentgateway-enterprise-budget-dimensions
kubectl get enterpriseagentgatewayrolebindings.enterpriseagentgateway.solo.io
kubectl get enterpriseagentgatewaypolicies.enterpriseagentgateway.solo.io -A
```

控制面复用现有目标解析与策略下发路径。支持 traffic.authorization、backend.authorization、backend.mcp.authorization 和[企业模型的 spec.policies.authorization](contracts/README.md#自动选模)。支持现有控制面可解析的 Gateway、Route 和后端目标。静态 roles.anyOf 和 ent.has_role 的字符串常量只下发引用的角色。ent.has_role 使用运行时计算的参数时，代理会收到全部有效的角色映射。绑定中的主体信息仅应提供给受信任的代理。

启用前检查现有路由及 [EnterpriseAgentgatewayBackend](https://docs.solo.io/agentgateway/kubernetes/latest/reference/api/api/#enterpriseagentgatewaybackend)。原本无法解析的 backendRefs 可能开始转发。只有在另行配置并验证认证后才开放入口。HTTPRoute 和策略引用均需明确填写 `group: enterpriseagentgateway.solo.io`、`kind: EnterpriseAgentgatewayBackend` 和名称。名称相同的 AgentgatewayBackend 与企业后端独立解析，标签选择器只匹配对应类型和命名空间。跨命名空间使用 ReferenceGrant 时也必须填写正确的组和类型。

当前支持与 AgentgatewayBackend 共用的 spec，包括 `mcp.targets`。无法完整解析的后端（例如使用 `entMcp`、`entBatch`、`policies.entConnector`）不会下发。企业后端暂不支持内联 MCP authentication 或在内联授权表达式中调用 ent.has_role。请用 EnterpriseAgentgatewayPolicy 绑定角色。backend.mcp.authorization 应指向整个后端，在 MCP 授权中指定 sectionName 会触发告警并拒绝该后端的全部工具访问。此路径不回写企业后端 status，需检查代理下发和实际调用结果。企业原生认证策略不在此开关的实现范围内。

在隔离测试环境中，先对受保护路由验证未认证、已认证但角色不匹配、已认证且角色匹配三种请求。删除测试绑定后，确认相同凭据无法继续访问，再允许业务流量。不要通过关闭插件来撤权，关闭插件会移除对应的授权策略。

以下联测会创建临时 API Server，使用上文契约测试的 AGW_CONTRACTS 与 KUBEBUILDER_ASSETS。要运行真实代理请求，还需将 AGENTGATEWAY_BIN 指向本次构建的可执行文件，并把 AGW_TEST_TENANT_DATABASE_URL 指向一次性 PostgreSQL 数据库。测试包含数据库初始化，请勿使用生产库。

```sh
go test -count=1 -v ./controller/pkg/enterprise -run '^TestTrafficRoleDelivery$'
```

## 为受管 Gateway 配置共享 PostgreSQL 预算库

使用包含此功能的控制器和代理镜像。这里配置的是上文的 `agw` 控制面 Helm Release，和管理界面的 Release 分开。[官方安装说明](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/setup/)要求一个安装中的所有 Gateway 共用同一后端。切换后端不会迁移旧用量。已有 RLS 的集群先按[迁移步骤](BUDGET-ROLLOUT.md)备份并保留旧服务。下列步骤只验证数据库连接及建表，原生策略是否已执行还需要通过实际请求和计数验证。

**先确认信任边界。** 控制器会向每个受管 Gateway 所在的命名空间复制数据库凭据。能够读取 Secret、创建 Pod 或修改代理工作负载的用户可能取得这份凭据。仅在信任所有目标空间的安装中启用。为预算单独创建数据库和受限用户，允许建表、迁移和读写预算表，限制网络来源。按代理 Pod 总数和滚动升级的额外副本规划连接数。默认每个代理 5 个连接，配置过大会增加内存和数据库负担。

准备只读文件 `/secure/agw-budget-url`，内容为 PostgreSQL URL，用户名及密码中的特殊字符使用百分号编码。先创建 Secret，再给上文安装命令追加 [postgres.yaml](contracts/postgres.yaml)。已有安装可以使用以下命令，保留原有镜像及配置。

```bash
kubectl -n agw-system create secret generic agw-budget-postgres --from-file=url=/secure/agw-budget-url \
  --dry-run=client -o yaml | kubectl apply --server-side -f -
helm upgrade agw controller/install/helm/agentgateway -n agw-system --reuse-values \
  -f deploy/enterprise/contracts/postgres.yaml --wait
kubectl -n "$NS" get gateway
# 设置为实际 Gateway 名称
GW=ingress
kubectl -n "$NS" get secret "$GW-agw-database" -o custom-columns=NAME:.metadata.name,VERSION:.metadata.resourceVersion
kubectl -n "$NS" rollout status deployment/"$GW" --timeout=180s
kubectl -n "$NS" logs deployment/"$GW" -c agentgateway | grep 'xDS budget database schema is ready'
```

使用 DaemonSet 时将命令中的 `deployment` 换成 `daemonset`。控制器只复制 `database.url.secretKey` 指向的值到目标 Secret 的 `url` 键，通过必需的 `secretKeyRef` 注入代理。预算连接优先使用此 URL，本地配置、请求日志与旧版计量保持各自连接。源 Secret 或键缺失时新 Pod 会出现 `CreateContainerConfigError`。同名 Secret 归属不符时检查 Gateway 的 `Programmed` 状态，控制器不会接管该 Secret。

轮换时更新源 Secret，等待所有目标版本变化、工作负载滚动完成并逐一验证新连接，最后再撤销旧凭据。不要把 URL 写入 Helm 参数、配置文件或工单。

```bash
kubectl -n agw-system create secret generic agw-budget-postgres --from-file=url=/secure/agw-budget-url \
  --dry-run=client -o yaml | kubectl apply --server-side -f -
```

### 预算库故障与恢复

xDS 代理在启动时尝试连接 PostgreSQL 并加载已有用量。配置格式错误会阻止启动。连接或初始化失败时，日志会报告故障，代理使用从零开始的本地计数，并在每次失败后等待 5 秒再重试。数据库恢复时，代理将持久化用量与当前窗口内尚未写入的增量相加。运行期间断库则保留上次同步的用量，继续在本地扣减。详见[官方预算行为](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/#enforcement-details)。

初始化和单次同步的整体超时各为 12 秒。正常情况下每个副本每 5 秒同步一次。请求完成后才计费，并发请求、流式响应、同步延迟和断库都可能导致超额。以 50 个 Token 的额度为例，两副本在同步前各完成两个 32 Token 请求，合计可达 128。断库期间没有跨副本的严格上限。代理在提交同一批增量时同步记录批次，收到提交确认前会用原批次号重试。确认前的增量保存在内存中，进程退出时尚未提交的部分会丢失。恢复前避免滚动重启。旧窗口已经结束的增量不会计入新窗口。

### 连接器个人授权查询与撤销

适用于已部署[官方 Identity Service](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/identity-service/setup/) 和外部 OIDC 的集群。此 UI 适配器不部署 Identity Service。先参考[资源校验](contracts/README.md#校验可选的-identity-service-资源)和[上游连接器配置](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/connectors/configure/)，再把下面的值合并进现有 UI values。

```yaml
ui:
  features:
    connectors: true
  controller:
    namespace: agentgateway-system
    serviceName: enterprise-agentgateway
```

- 默认关闭。namespace 默认使用 UI release 所在空间，serviceName 填控制器 Service 名，后端追加 `-identity`。启用前必须按[官方 NetworkPolicy](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/identity-service/setup/#network-policy)限制集群内明文 HTTP 7778 只允许受信代理和 UI Pod 访问。按实际标签调整策略并验证隔离，跨节点传输使用加密网络。禁止向公网开放该端口，避免上游凭据暴露。
- 确保 Identity Service 的 `trust.issuers` 接受 UI 的发行方和访问令牌受众。连接器 Bearer 请求由 Identity Service 按其独立信任配置验证。不要将连接器专用受众加入管理 API 的白名单。浏览器登录仍校验 UI 受众，配置 IdP 使前端访问令牌同时包含 UI 和连接器受众。开启此功能后，UI 单副本进程在有界会话缓存中额外保留已验证的用户访问令牌，仅在会话有效时用于向 Identity Service 发起查询。注销会移除缓存条目，过期条目在下次访问或被淘汰时释放。连接器和共享目录写入入口都关闭时不会缓存此令牌。
- 按[个人授权 API](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/connectors/use/#revoke)使用本人短时 Bearer 令牌。访问 `GET /api/connectors/v1/me` 核对主体，`GET /api/connectors/v1/targets` 查看目标，`GET /api/connectors/v1/grants` 取得本人记录，`GET /api/connectors/v1/status?audience=...` 中 audience 使用 URL 编码。确认 ID 和目标后用 Bearer 调用 `DELETE /api/connectors/v1/grants/<id>`，预期返回 204。仅凭浏览器会话不能撤销。刷新后重查，新会话访问上游可能受最多五分钟的代理缓存影响。不要记录 Authorization、Cookie、授权码或带凭据的请求。
- 身份服务不可用时查询失败，不能根据错误响应推断已授权。上游 OAuth 发起和回调尚未接入。

按[官方使用指南](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/connectors/use/)打开 `/connectors`，该入口跳转到同一前端的 `/ui/connectors`。查询参数 `audience` 仅用于定位行，授权状态由服务响应决定。没有配置此功能时，Standalone 和 K8s 都隐藏导航。当前可查看授权、上次使用、目标详情和移除记录。Connect 与 Reconnect 暂不可用，不能从此页面开始 OAuth。服务不可用时检查服务地址、网络策略、令牌受众和 Identity Service 就绪状态。

启用 Connectors 时，K8s Playground 对可用的单后端 MCP 路由请求协议 `2025-11-25`，也接受网关协商为 `2025-03-26`。未声明 `elicitation.url`，按[官方 MCP 客户端说明](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/connectors/about/#mcp-client)处理初始化的 `instructions` 和工具返回的文本授权提示。只有目标属于当前后端、同时出现在登录用户的目标清单中时，才显示本站 Connectors 链接。提示不代表实际授权状态。确认浏览器登录身份与路由令牌的用户一致，在企业环境完成授权后手动重新连接，工具不会自动重试。此流程与旧 STS Elicitations 分开。

按[官方会话说明](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/connectors/about/#after-connect)，有状态目标在授权后可能对旧会话返回 404 `session not found`。撤销后，代理缓存最多延迟五分钟。若旧会话返回 HTTP 500 且 JSON-RPC 报错 `-32603` 和 `failed to send message`，Playground 也会清除会话。点击 Connect 刷新工具列表，再决定是否重试原操作。

#### 在本机复测两名用户的授权隔离

安装 UI 依赖和 Playwright Chromium 后，在仓库根目录执行以下命令。测试使用本地 TLS OIDC 测试服务和模拟的 Identity Service，预置同一目标的两份授权，无需集群或真实 GitHub 凭据。

```bash
(cd ui && pnpm build)
export AGW_TEST_BROWSER=1 AGW_UI_DIST="$PWD/ui/dist"
export AGW_SCREENSHOTS="$(mktemp -d)"
go test -count=1 -run '^TestConnectorSessions$' ./controller/pkg/enterprise
ls "$AGW_SCREENSHOTS"
```

两个独立的 Chromium 会话通过 PKCE 登录后应高亮同一目标。Bob 尝试撤销 Alice 的授权应返回 403，Alice 使用自己的 Bearer 令牌连续撤销两次均返回 204。对照 `alice-before.png`、`alice-after.png` 和对应的 `bob-*.png`，只有 Alice 变为 Not authorized。该用例不覆盖浏览器向上游申请新授权的过程。

### 连接器管理员 API

使用[官方管理 API](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/connectors/use/#admin)。沿用上述开关和 Identity Service，不增加管理员页面。必须显式携带短期 Bearer 令牌，不能使用浏览器 Cookie。先调用 `GET /api/connectors/v1/me` 确认 `admin` 为 true。实际权限由 Identity Service 按 EnterpriseIdentityConfig 的 `spec.trust.admins` 验证，带有 `act` 声明的委托令牌不能用于管理员操作。UI 全局角色不会自动授予此权限。

| 路径（相对 `/api/connectors/v1/admin/`） | 用法 |
|---|---|
| `GET targets` | 按目标汇总授权 |
| `GET grants` | 可按 `issuer`、`subject`、`audience`、`status` 过滤。只用 subject 查询会匹配不同 issuer 下的同名主体 |
| `GET audit` | `limit` 为 1 到 500。下一页将响应的 `next_after` 作为 `after` 传回 |
| `POST revoke` | 发送 JSON，最大 64 KiB。只允许选择一个范围，成功返回 204 |

批量撤销前先过滤 grants 并核实范围。按目标使用 `{"audience":"solo-connector://enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/ai-platform/wiki-mcp/search"}`，按用户使用 `{"subject":{"issuer":"https://id.example","claim":"sub","value":"alice"}}`。省略 claim 会匹配任意主体声明。**`{"all":true}` 会撤销整个安装实例的全部授权**。操作后检查 grants 和 audit，另按需在上游供应商处撤销令牌。

### Tracing 的读取权限

参照[官方 Trace 载荷授权与元数据表](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/about/#trace-payloads)。启用 OIDC，并按上文配置已有 ClickHouse。关闭成本功能时也可以单独配置 `ui.backend.clickhouse.secretRef` 与 `generateConfig: false`，或者使用 `ui.clickhouse.external.enabled` 指向外部服务。使用专用只读用户和 TLS。Chart 不安装 Collector 或表。确保已启用 OTLP Trace 导出，配置可信 Collector 将数据写入连接所选数据库的 `otel_traces_json`。

- 读取 Timestamp、TraceId、SpanId、ParentSpanId、Duration（纳秒）、ResourceAttributes 和 SpanAttributes。两类属性支持 ClickHouse JSON 或 Map(String,String)。Collector 必须覆盖资源属性 cluster_name 为 `ui.cluster`。限制了 watchNamespaces 时还需覆盖资源属性 k8s.namespace.name 为实际工作负载命名空间。不要接受客户端自行提供的资源归属，也不要把跨租户代理的共享命名空间当作业务归属边界。
- [Routes](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/explore/) 列表按最近 5 分钟显示 Active HTTPRoute 的 p95，一次最多查询 200 条，可通过搜索缩小范围。详情最多查询 30 天。按集群和 `route` 或 `agw.route` 的 `namespace/name` 汇总 HTTP 请求跨度，4xx 和 5xx 计为错误。结果受采样影响，包含同名路由重建前及所有后端的流量。无样本时保留空白，不补零。
- Gateways 详情仅汇总当前网关可见的 Active 路由，按请求跨度的 `gateway` 或 `agw.gateway` 精确匹配网关的 `namespace/name`。缺少网关标签的跨度不计入。汇总曲线和关联表的 p95 使用同一时间范围。未能完整读取路由列表时不展示网关汇总。View JSON 只显示清单已返回的安全字段。按[官方操作](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/explore/#gateways)，拖选网关图表中的时间段可放大查看，双击复位。三张趋势图同步显示，汇总和路由表始终按顶部时间范围计算。
- 列表、搜索和按 ID 查看都在查询中限定集群与监听范围，缺少必需标签的记录不可见。搜索窗口最多 30 天，单次最多 100 条、8 MiB。按 ID 查看时可以访问保留期内的历史请求。使用 trace ID 或 `traceId.spanId` 定位。搜索只匹配 ID 和公开元数据，不检索正文。
- coarse 模式按全局角色读取。fine-grained 模式默认允许查看元数据，只有匹配 `agentgateway:traces:payloads` 的 view 或覆盖它的通配授权才可查看载荷，global.Admin 单独不生效。授权覆盖整个可见范围。在 UI 获取数据前即脱敏。数据库和独立导出仍须单独管控。
- `ui.rbac.traces.metadataAllowlist` 只扩展明确的标量及标量数组属性。对象不会暴露其子属性，不支持通配符。下例将请求中的用户标识公开给所有能查看这条 Trace 的人员，部署前确认符合隐私要求。

```yaml
ui:
  rbac:
    mode: fine-grained
    traces:
      metadataAllowlist:
      - gen_ai.request.user
```
