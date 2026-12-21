# Gateway API 与企业 Operator 部署

本节从仓库根目录执行。只在全新的测试命名空间操作。需要 Kubernetes、支持 NetworkPolicy 的 CNI、默认 StorageClass、Helm 3、kubectl、Bash、jq、OpenSSL 和 sha256sum。控制面安装需要管理 CRD、ClusterRole 和 GatewayClass 的权限。集群节点必须能拉取三个相同版本的[发布镜像](README.md)。以下使用 amd64 和已授权拉取的节点，版本为示例。

Kubernetes 模式以命名空间为隔离边界。Operator 权限包括读取该命名空间内的 Secret，请勿与不受信任的业务混用。命名空间内配置权限与流量凭据分开授权。需要组织、工作空间与员工批量管理时，请使用 [Standalone 模式](README.md)。

## 安装控制面

先确认当前上下文和集群已有的控制器。已有 Gateway API 或其他团队共用 CRD 时，和集群管理员核对兼容性后再更新。下例对应 go.mod 中的 Gateway API v1.7.0。

```bash
kubectl config current-context
export REGISTRY=ghcr.io/rambow-cloud
export TAG=enterprise-v1.0.0
export NS=red
CHART=controller/install/helm
kubectl create namespace "$NS"
kubectl apply --server-side -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.0/standard-install.yaml
helm upgrade --install agw-crds "$CHART/agentgateway-crds" -n agw-system --create-namespace --wait
helm upgrade --install agw "$CHART/agentgateway" -n agw-system --wait \
  --set-string image.registry="$REGISTRY" --set-string image.tag="$TAG" \
  --set-string controller.image.repository=agentgateway-controller \
  --set-string proxy.image.repository=agentgateway
kubectl wait --for=condition=Accepted gatewayclass/agentgateway --timeout=120s
helm upgrade --install access "$CHART/agentgateway-enterprise" -n "$NS" --wait \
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

本例使用 10 分钟的专用服务账号令牌管理 UI，企业部署可换成真实 Kubernetes 用户和组。服务账号当前只用作演示，禁止把它的令牌分发给多人。样例的流量主体为 alice，每月预算为 100000 tokens。身份令牌只用于管理，随机虚拟密钥只用于推理。

```bash
kubectl -n "$NS" create serviceaccount gateway-manager
CLIENT_KEY=$(openssl rand -hex 32)
HASH=$(printf '%s' "$CLIENT_KEY" | sha256sum | cut -d' ' -f1)
SUBJECT="system:serviceaccount:$NS:gateway-manager"
sed -e "s/kind: Group, name: gateway-managers/kind: User, name: $SUBJECT/" \
    -e 's/^- kind: Group$/- kind: User/' \
    -e "/^- kind: User$/{n;s/^  name: gateway-managers$/  name: $SUBJECT/;}" \
    -e "s/sha256:0\{64\}/sha256:$HASH/" examples/kubernetes-enterprise/resources.yaml \
    | kubectl -n "$NS" apply -f -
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

使用 `kubectl -n red port-forward deployment/access-access 18081:8080`，打开 http://127.0.0.1:18081/ 。在可信终端执行以下命令生成临时令牌并在页面连接，不要将令牌粘贴到工单或日志。

```bash
kubectl -n red create token gateway-manager --audience=enterprise.agentgateway.dev --duration=10m
```

kubectl 或 GitOps 创建的对象在 UI 中只读。UI 创建的资源由 UI 管理。权限需同时满足 TokenReview、SubjectAccessReview 和 EnterpriseAgentgatewayRBACPolicy。管理页面的 JSON 编辑器不会修改 Gateway、HTTPRoute 或外部 Git 仓库。

## 常见故障

- **策略一直未就绪**。检查 `kubectl -n red logs deployment/access-access`、同名 chat 路由、生成的 agw-access-chat 策略和原生控制器状态。已有同名 Secret 或策略时控制器拒绝接管，先排查归属。
- **代理启动失败**。核对镜像标签、Secret 文件末尾换行、PostgreSQL 连接、PVC 权限、fsGroup 10101 和 StorageClass。查看生成的 ConfigMap，确认 rawConfig 中的 metering 已投影。
- **管理界面 403**。检查令牌过期时间、audience、服务账号完整用户名、RoleBinding 与企业管理授权是否一致。访问审计时不要打印令牌。
- **升级或失联**。暂停发布，保留运行中的代理，参照[运维手册](../../examples/standalone-rbac/OPERATIONS.md)核对 xDS 确认、账本和撤权。只做清单校验时，可在本地 Dex 运行且测试集群已安装全部 CRD 后使用 `KUBE_CHECK_NAMESPACE=red deploy/enterprise/check.sh` 做服务端 dry-run。

## 自动验收

从仓库根目录运行 `deploy/enterprise/images.sh build` 后，执行 `deploy/enterprise/kind.sh`。需要 Linux、Docker、Go（通过 tools/kind 运行固定版本的 kind）、Helm、kubectl 和上文所列命令行工具。使用自定义镜像时，两步使用相同的 `IMAGE_PREFIX` 与 `IMAGE_TAG`。集群镜像、PostgreSQL 和 Python 测试服务需要联网拉取。

脚本创建独立 kubeconfig 和临时单节点集群，加载三个待测镜像，安装原生与企业控制器。通过真实 Gateway、PVC 和本地模拟供应商验证未知密钥拒绝、有效密钥调用、撤权拒绝及 PostgreSQL 账本归属。退出时删除该测试集群。该测试通过回环端口转发访问代理，不验证生产 CNI 的隔离效果或多节点容灾。

### 双网关故障演练

`deploy/enterprise/kind.sh` 只在新建的临时集群中执行。它为同一个 HTTPRoute 添加第二个 Gateway，分别分配 metering.gateway、持久卷和拒绝外部入站的网络策略。每个 Deployment 始终只有一个 Pod，升级使用 Recreate。不要让多个写入进程共享 outbox。

1. 两个入口分别验证无效凭据被拒和正常请求计量。每次成功请求由模拟供应商返回 110 tokens。
2. 暂停入账，两个入口继续接收请求。核对各自挂载的 PVC，替换第二个 Pod 并核对新 UID 和原卷，恢复入账后检查每个入口累计 220 tokens，确认重放没有丢单或重复。
3. 停止原生控制器和企业 Operator，保持 Kubernetes API 与数据库在线。检查已下发的授权仍然生效。控制器离线期间新撤权不能保证实时传播，紧急情况请先在入口阻断流量。
4. 重启两个控制器，重新验证第二个入口能发起请求，检查两个入口各累计 330 tokens。撤销角色，等待原生策略的两个 Gateway 祖先均观察到拒绝规则的新版本，再确认两端均拒绝原凭据。Operator 的 MissingRoleBinding 只表示已作出撤权决定，断连重试期间仍有旧权限生效窗口。紧急撤权先隔离入口，直到各入口实测拒绝后再放流。

生产部署还需跨故障域调度、支持重新挂载的独立卷和上游健康检查。使用客户集群的故障切换与存储恢复指标单独验收。单节点 kind 无法验证节点或可用区故障。
