# 企业版配置与 CRD 对照

基准为 [Solo Helm](https://docs.solo.io/agentgateway/kubernetes/latest/reference/helm/agentgateway/) v2026.12.2、[CRD Chart](https://docs.solo.io/agentgateway/kubernetes/latest/reference/helm/agentgateway-crds/) 和 [Standalone schema](https://docs.solo.io/agentgateway/standalone/latest/reference/configuration/config.json)。使用 Python 3、PyYAML 6（含 libyaml）、Helm 3.18.6 和项目 Go 工具链。从仓库根目录执行以下命令。

```bash
export AGW_CONTRACTS="$(mktemp -d)/reference"
export KUBEBUILDER_ASSETS="$(setup-envtest use -p path 1.37.x)"
python3 deploy/enterprise/contracts/verify.py "$AGW_CONTRACTS" --cache "$HOME/.cache/agw-contracts"
python3 -m unittest discover -s deploy/enterprise/contracts
go test -v -count=1 ./deploy/enterprise/contracts
```

如已有 envtest 的 kube-apiserver 和 etcd，可直接使用其目录作为 KUBEBUILDER_ASSETS。测试强制使用新建的临时集群。脚本首次拉取 3 个官方包和 config.json，后续可离线复用缓存。包、schema、渲染结果或 17 种完整 CRD spec 的摘要发生变化都会失败。latest 变更时请用已核验的缓存复现，并单独评审升级。使用新的输出目录，保留先前的基准。

- 原始 values.yaml 按 Chart 路径保存，包含 UI 子 Chart。仅渲染测试文件里的占位值，无真实凭据。主 Chart 各场景都引用外部授权 Secret，未启动商业版或安装控制器。
- kubernetes 和 standalone 保存默认清单。kubernetes-oidc 使用[双客户端](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/identity-providers/generic-oidc/)及 [Postgres 预算配置](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/setup/)并开启成本管理。standalone-oidc 挂载[独立 UI 配置](https://docs.solo.io/agentgateway/standalone/latest/documentation/setup/ui/secure-ui/)。JSON 保留挂载、环境变量和配置内容，Secret 的 data、stringData 仅保留键。禁止将生产输入放进样例。
- `kubernetes-autoauth` 仅在上游 Chart 增加 `ui.enabled=true`。空 issuer 时，[内置 IdP](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/identity-providers/) 与 UI 同 Pod，用户取 `sub`，组取 `Groups`，无默认角色。此项验证上游渲染。本项目[空 issuer 的行为](../KUBERNETES.md)仍是 TokenReview，未实现内置 IdP 的客户端注册与登录。
- `kubernetes-rls` 使用 [rls.yaml](rls.yaml) 渲染官方 Helm 安装模式。安装共享服务时把同一文件传给本项目的 `agentgateway` Chart。另按[迁移演练](../BUDGET-ROLLOUT.md)核对三种 API、代理投递和实际用量。测试比较服务的 gRPC、就绪、缓存端口、探针和 Redis 连接配置。默认按 GatewayClass 自动部署、调试端口和追踪尚未对齐。
- 本地服务复用控制器镜像，单独运行 `rate-limiter` 子命令。安装时生成 TLS 身份与签名密钥，内置 Redis 额外启用密码和键权限。在线 Helm 升级复用现有 Secret。离线重复渲染会生成新值，避免把渲染结果提交到仓库。更换 Secret 后需重启使用它的工作负载。内置缓存没有持久化，重启会清零。生产环境可用 `rateLimiter.redis.external.url` 指向独立 Redis 的 `host:port`，配合 `auth` 和 `certs` 引用 Secret。暂不支持 Redis 集群。
- samples 来自 [RBACPolicy](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/about/)、[RoleBinding](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/security/authorization/role-based/about/)、[Budget](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/) 和上述预算安装教程。Go 测试在 envtest 中安装锁定的17 种 CRD，使用严格 server-side apply dry-run 验收正反例。

默认运行只验证上游基线。对照本地候选时，在生成新目录的命令后追加以下参数，首个差异路径会显示在错误消息中。

- `--compare candidate-crds.yaml` 输入渲染出的多文档 CRD 文件。16 种默认资源必须齐全且唯一，额外 CRD 会报错。可选的 EnterpriseIdentityConfig 一旦出现就校验完整 spec。启用连接器时追加 `--identity` 要求第 17 种也齐全。旧的 enterprise.agentgateway.dev 组会失败。
- `--render kubernetes-oidc candidate.yaml` 输入等价的完整 Helm 清单。使用相同 release enterprise-agentgateway、Namespace agentgateway-system 与样例覆盖，顺序也参与对照。Secret 值不参与比较。

验证器不写入现有集群，不会迁移或接管已安装的资源。删除本次创建的本地基准目录即可清理。

### 在新集群安装官方 CRD

下列流程仅用于尚未安装这些 CRD 的新集群。需要集群管理员权限。先完成上方的校验，再从相同的缓存读取锁定的上游包。默认模式渲染 16 种资源，包括 EnterpriseAgentgatewayBackend、EnterpriseAgentgatewayRBACPolicy、EnterpriseAgentgatewayExternalSecret、AgentgatewayParameters、AuthConfig、WAFPolicy 和 EnterpriseListenerSet。按[官方身份服务文档](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/identity-service/setup/)启用 Identity Service 时，把下方 `identity` 改为 `true`，增加 EnterpriseIdentityConfig。

```bash
set -euo pipefail
identity=false
cache="$HOME/.cache/agw-contracts"
chart="$cache/enterprise-agentgateway-crds-v2026.12.2.tgz"
work=$(mktemp -d)
kubectl config current-context
helm template agw-crds "$chart" -n agw-system --set installIdentityConfigCRD="$identity" >"$work/crds.yaml"
verify_args=()
if [[ "$identity" == true ]]; then verify_args+=(--identity); fi
python3 deploy/enterprise/contracts/verify.py "$work/reference" --cache "$cache" \
  --compare "$work/crds.yaml" "${verify_args[@]}"
kubectl create --dry-run=server -f "$work/crds.yaml" >/dev/null
helm install agw-crds "$chart" -n agw-system --create-namespace \
  --set installIdentityConfigCRD="$identity" --wait
kubectl wait --for=condition=Established --timeout=120s -f "$work/crds.yaml"
```

这是[集群部署](../KUBERNETES.md)中 `helm upgrade --install agw-crds` 的替换步骤。不要叠加安装本地同名 Chart。本地开源 Chart 和上游 Chart 共用部分 GVK，即使只有字段说明变化，完整 spec 对照也会报告差异。后面的本仓控制器与管理服务仍按部署文档安装。为兼容旧版，管理服务 Chart 还包含 `enterprise.agentgateway.dev` 资源，这些额外的项目资源不计入官方集合。不要将 Gateway API、旧版或其他 Chart 的 CRD 拼到对照文件。

上游定义一致只能证明 API Server 可以识别相同结构。各资源的运行支持、外部服务与开关仍须分别核实。未部署对应控制器时，创建成功不代表策略已执行。升级前导出已安装的 CRD 与实例，核对存储版本、转换和所有权。在隔离环境重放旧数据。验证失败应停止升级并保留旧控制器和原资源，不要通过删除 CRD 或强制接管来回滚。

## 验证集群级流量角色

本仓库的 agentgateway-enterprise Chart 包含官方 v2026.12.2 集群级 RoleBinding。已有 Helm release 升级时，先对照集群上的 CRD。Helm upgrade 不会自动更新 crds 目录中的定义。以下命令只检查差异和请求合法性。

```bash
kubectl diff -f controller/install/helm/agentgateway-enterprise/crds/enterpriseagentgateway.solo.io_enterpriseagentgatewayrolebindings.yaml
# 安装 CRD 后验证样例
kubectl apply --server-side --dry-run=server --validate=strict -f deploy/enterprise/contracts/samples/role.yaml
kubectl get enterpriseagentgatewayrolebindings.enterpriseagentgateway.solo.io
```

[官方流量角色](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/security/authorization/role-based/about/)通过 subjects[].dimensions 授予 roles，适用于整个集群。旧组 enterprise.agentgateway.dev 同名资源按 Namespace 管理密钥摘要，两组资源可同时存在。查询时请使用完整资源名。安装定义和通过 API 校验仅说明资源可存储，流量授权还依赖控制器、身份维度和引用角色的策略。

## 旧资源迁移预检

预检只读取两个本地 JSON 快照和锁定的 CRD 目录，不连接 API Server。先核对当前上下文，确认两个资源组覆盖的命名空间、CRD 和 list 权限齐全。源文件含凭据摘要，请保存在私有目录，禁止上传。以下命令在仓库根目录执行，AGW_CONTRACTS 指向前面生成的基准。

```bash
set -eu
umask 077
dir=$(mktemp -d)
snapshot() {
  local group=$1
  kubectl get "enterpriseagentgatewaybudgets.$group,enterpriseagentgatewaypolicies.$group,enterpriseagentgatewayrolebindings.$group,enterpriseagentgatewayrbacpolicies.$group" -A --show-managed-fields -o json
}
snapshot enterprise.agentgateway.dev >"$dir/source.json"
snapshot enterpriseagentgateway.solo.io >"$dir/target.json"
sha256sum "$dir/source.json" "$dir/target.json" >"$dir/before"
rc=0
python deploy/enterprise/contracts/preflight.py "$AGW_CONTRACTS" \
  "$dir/source.json" "$dir/target.json" >"$dir/report.json" || rc=$?
sha256sum -c "$dir/before"
echo "$dir/report.json"
exit "$rc"
```

若目标组尚未安装，先由集群管理员确认四个目标 CRD 均不存在，才可将第二次 snapshot 替换为 `printf '%s\n' '{"apiVersion":"v1","kind":"List","metadata":{},"items":[]}' >"$dir/target.json"`。禁止用空列表代替权限错误或部分导出的结果。多资源查询没有跨类型事务，切换前冻结配置写入并重新导出。

退出码 2 表示输入或契约异常，1 表示需要人工处理，0 仅表示快照没有旧资源。当前四类旧 spec 均存在不等价字段。报告中的引用按 kind、namespace、name 排列，Cluster 目标的 namespace 为空。每条来源记录标识、所有者、管理标签、对象指纹及目标定位，不输出原始 spec。RoleBinding 同名汇聚、已有目标、缺失引用均标为冲突。虚拟密钥摘要不能还原原始凭据，保留摘要的路径见下文。旧授权依赖集群权限，禁止直接放宽为 manage。

保留原控制器版本、values、源快照和账本备份。按报告顺序先与资源所有者解决命名与权限，再在隔离环境验证新凭据、角色、预算及策略引用。验证前不切流、不接管已有对象、不删除旧 CRD。若切换后发现异常，停止新写入，核对增量用量和密钥撤销记录，再将入口切回原控制器。不要用旧快照覆盖已经发生变化的账本或恢复已撤销凭据。

对照清单现在也涵盖原生与企业组的 Backend、Model。四种原管理资源的迁移边界保持不变。清单读取无需安装额外控制器，请勿将对照包整体写入已有集群。

### 旧虚拟密钥摘要

旧 RoleBinding 的 SHA-256 摘要可保留在[官方 ConfigMap 认证来源](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/virtual-keys/)中。摘要无法还原明文。其他来源需要明文时请重新签发，再逐个撤销旧键。转换不迁移角色、授权、预算或使用记录。

先检查来源处于活动状态，所有 subject 均有可信的 user 且属于同一个已核实的组。审核 virtualKey 与全局角色、预算和其他键集的 ID 是否冲突。使用新名称、专用标签，确认没有宽泛的 configMapSelector 会提前激活这些凭据。**写权限是认证边界。** 控制器会合并同一命名空间内所有匹配标签的 ConfigMap。能创建、更新、补丁修改或重新打标签的主体可以自行增加凭据和伪造用户或组。迁移前用 Kubernetes RBAC 限制该命名空间 ConfigMap 的写入，或使用准入策略同时约束新建、换标、删除重建与内容变更。核实只有可信的凭据管理员能操作这些对象。不能保证时停止迁移。ConfigMap 不是保密存储，请限制读取，特别是低熵旧凭据应直接轮换。示例在仓库根目录执行，需 Python 3.9+、PyYAML 和 jq。

```bash
set -eo pipefail
umask 077
src=$(mktemp)
out=$(mktemp)
binding=enterpriseagentgatewayrolebindings.enterprise.agentgateway.dev
kubectl -n team-a get "$binding" staff -o json --show-managed-fields > "$src"
python deploy/enterprise/contracts/hashed_keys.py --name legacy-hashed --group finance < "$src" > "$out"
kubectl create --dry-run=server -f "$out" -o name
```

工具只接受单个旧版本对象，不读取集群。它保留命名空间及每个 keyHash，将 virtualKey 映射到数据项名称和 metadata.id，写入 metadata.user 与明确提供的 metadata.group。拒绝受控对象、重复 ID、重复摘要、缺失用户和无效摘要。GitOps 对象请在来源仓库核查和迁移。混合组不要统一赋予相同组。请勿打印或提交输出文件。

冻结旧绑定写入，核实等效授权与预算已在隔离环境验证后，新建 ConfigMap。以下步骤校验源 UID 和 resourceVersion，限定选择器只匹配新建对象，并比较实际数据。任何一步失败立即停止，禁止覆盖同名对象。

```bash
selector=agentgateway.solo.io/virtual-key-set=legacy-hashed
check_source() {
  kubectl -n team-a get "$binding" staff -o json |
    jq -e --slurpfile before "$src" '.metadata | [.uid,.resourceVersion] == ($before[0].metadata | [.uid,.resourceVersion])' >/dev/null
}
check_source
kubectl -n team-a get configmaps -l "$selector" -o json | jq -e '.items | length == 0' >/dev/null
kubectl create -f "$out" -o name
kubectl -n team-a get configmaps -l "$selector" -o json |
  jq -e --slurpfile planned "$out" '(.items | length) == 1 and .items[0].metadata.name == $planned[0].metadata.name and .items[0].data == $planned[0].data and ((.items[0].binaryData // {}) == {})' >/dev/null
check_source
```

保持写入限制，在切换前再次确认选择器只匹配预期对象。替换同命名空间的 EnterpriseAgentgatewayPolicy 中原有的 apiKeyAuthentication 块，保留其余策略、目标和预算。不要同时保留 secretSelector 或 secretRef。

```yaml
apiKeyAuthentication:
  mode: Strict
  configMapSelector:
    matchLabels:
      agentgateway.solo.io/virtual-key-set: legacy-hashed
```

逐一确认有效凭据、拒绝访问、归属和预算后再移除旧路径。回滚前将已撤销、轮换、人员停用记录同步到旧来源，确认废弃凭据不会恢复后再还原原策略，确认新选择器不再生效。无法核实就不要回滚到旧来源。核查 ConfigMap 没有其他消费者后再清理。测试用临时 PG、envtest 和实际代理运行 TestBudgetDelivery，覆盖摘要命中、明文拒绝和移除原认证源。

### 旧版限流服务的资源契约

[预算后端说明](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/)中提到的 RateLimitConfig 位于同一 CRD Chart 的 `files/crds/ratelimit.solo.io_crds.yaml`。对象为命名空间级 `ratelimit.solo.io/v1alpha1`，复数为 ratelimitconfigs，简称 rlc，有 status 子资源。该版本在根节点保留未知字段。API Server 严格模式也不会验证描述符和动作是否匹配。

[测试样例](samples/ratelimit.yaml)按[官方 RateLimitConfig API](https://docs.solo.io/gloo-edge/main/reference/api/github.com/solo-io/solo-apis/api/rate-limiter/v1alpha1/ratelimit.proto.sk/)构造。它只用于隔离集群的读写和 status 测试，不能作为可信身份来源，也不代表官方控制器的内部生成规则。Redis 计数、准入和切换行为必须单独实测。

### 预算回收验证

可选设置 `AGW_TEST_KUBE_CONTROLLER_MANAGER` 为与 envtest 同版本的官方 `kube-controller-manager` 可执行文件路径，再运行 `go test -v ./controller/pkg/enterprise -run '^TestBudgetGarbageCollection$'`。测试只连接临时 API Server，启用内置垃圾回收控制器，检查删除预算只回收有归属关系的 RateLimitConfig。无需当前集群凭据。

### 旧月预算逐批预览和切换

仅处理旧版 Kubernetes Operator 管理的 HTTPRoute 月预算。沿用上面的全量快照，在仓库根目录运行。需要 Python 3.9+、IANA 时区库、PyYAML 和 jq。脚本只输出预览，不访问集群。

```bash
umask 077
python3 deploy/enterprise/contracts/monthly.py "$AGW_CONTRACTS" \
  "$dir/source.json" "$dir/target.json" >"$dir/monthly.json"
jq '.[] | {namespace,budget,blocked,reserveNotMigrated}' "$dir/monthly.json"
```

返回 2 表示快照或契约无效，1 表示存在阻塞项。先解决每个 blocked 并重新导出完整快照。一个批次包含同一命名空间内共用该预算的所有路由。原角色授权和密钥由旧 Operator 继续维护。新策略只启用[官方预算执行](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/)，Same 会发现本空间所有预算。存在多套有效引用、目标预算、同名策略或跨空间发现冲突时停止自动转换。外部管理的策略必须在 GitOps 或 Helm 配置源处理，检查同步完成且不会恢复旧引用。此预览不处理 Standalone 或迁移旧账本。

Namespace 转为无 subject 的条目。User 转为 legacyBudgetUser 通配条目，身份解析失败时 Block。旧策略解除引用时通过仅用于旧组的 enterprise.agentgateway.dev/monthly-user 注解保留原 agwNative.user。必须先升级旧 Operator，再将预览中的 requiredAttribute 追加到预算维度 attributes，核验 legacyBudgetUser 的表达式为 apiKey.agwNative.user。只用于预算，不允许用于角色授权，不改变全局 apiKey.user。禁止使用可伪造的请求头作为身份。缺少用户或角色授权会阻止切换。月历、时区、单位、额度和超限动作保留。旧 reserve 无法等价转换，预览中的 reserveNotMigrated 供审计，新机制在响应后扣实际用量，可能超额。

1. 确认所有代理使用 PostgreSQL，维度有效。在月初切换，冻结所有相关配置，暂停流量，等待流式响应、旧预留和用量写入完成。备份源对象、策略、控制器版本和两套账本。确认新窗口无历史用量。中途回退也不会合并两套计数，不能在有业务用量的窗口无审核地切回旧额度。
2. 每次只选择一个批次。逐条核对路由、绑定、UID 和版本。对 create 列表中的每个对象执行 kubectl create --dry-run=server --validate=strict，核对命名空间和目标 HTTPRoute。任何漂移或校验错误都应停止并重新生成。不要自动覆盖已有对象。
3. 在流量仍暂停时，对 changes 中每个 route 依次应用 detach 的 JSON Patch，记录成功项。等待旧 Operator 同步代理，确认认证依然有效，agwNative 已没有 budget。创建 create 列表中的预算，再创建各条策略，记录创建的对象 UID。核对当前代的策略挂载和预算 Enforced 状态，再用受控请求核对每条路由只有一套扣费，确认用户跨密钥共享、不同用户分离后恢复流量。
4. 若任一步失败，保持停流。核对 UID 后仅撤销本次成功创建的策略和预算，先删策略，确认所有代理已卸载后再删预算。仅对已解除引用的旧策略应用 restore，等待原授权和旧 budget 恢复。补丁含 UID 和资源版本或 generation 与 spec 检查，重放或冲突时停下核查。比较账本，完成受控验收后再放量。不要在新策略生效时恢复旧引用。

以下示例只准备一批文件和执行服务端预检。补丁路径对应旧组的策略，切换与回滚各自执行上文的顺序。

```bash
jq -e --arg ns red --arg name shared \
  '[.[] | select(.namespace==$ns and .budget==$name and .blocked==null)] |
   if length==1 then .[0] else error("missing or blocked batch") end' \
  "$dir/monthly.json" >"$dir/batch.json"
jq '{apiVersion:"v1",kind:"List",items:.create}' "$dir/batch.json" |
  kubectl create --dry-run=server --validate=strict -f -
jq '.changes[] | select(.route=="chat") | .detach' "$dir/batch.json" >"$dir/chat.detach"
kubectl -n red patch enterpriseagentgatewaypolicies.enterprise.agentgateway.dev chat \
  --type=json --patch-file="$dir/chat.detach" --dry-run=server
```

配置好 AGW_CONTRACTS 和 KUBEBUILDER_ASSETS 后，运行 `go test -count=1 -v ./controller/pkg/enterprise -run '^TestNamespaceController$'`。临时 API Server 使用真实旧策略、授权、预算和 Secret，验证解除引用、创建两种新 CRD 对象、回滚和拒绝补丁重放。
使用隔离的空 PostgreSQL 设置 AGW_TEST_TENANT_DATABASE_URL，并将 AGENTGATEWAY_BIN 指向已构建的代理。执行 `go test -count=1 -v ./controller/pkg/enterprise -run "^TestMonthlyProxy$"`，验证同一用户两把密钥共用月额度，其他用户独立计数。

### GatewayClass 的共享扩展参数

[选择共享扩展](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/setup/customize/extensions/choose/)的 [parameters.yaml](samples/parameters.yaml) 在 GatewayClass 引用的命名空间选择限流器和缓存。字段为 `spec.sharedExtensions.ratelimiter`，Helm 单套安装使用 `rateLimiter`。官方 Gateway 级参数应省略 sharedExtensions，继承 GatewayClass 的配置。测试比较完整的 EnterpriseAgentgatewayParameters CRD，并用 API Server 验证合法示例和错误开关。安装该 CRD 只提供 API 存储和校验，按类部署仍需控制器实现。

### 自动选模

[model-auto.yaml](samples/model-auto.yaml) 演示 [AutoModelRouting](https://docs.solo.io/agentgateway/kubernetes/latest/reference/api/api/#automodelrouting) 的资源结构。安装包中的 EnterpriseAgentgatewayModel 使用 v2026.12.2 完整 CRD。示例引用同一命名空间已有的 internal-fast 和 internal-premium 两个具体模型。按从低成本到高能力的顺序填写 1 至 10 个目标，当前仅支持 `select: Top`。每项都需要 `modelRef`。若显式指定组和类型，两者都要填写。

契约测试会比对 Helm 安装对象的全部字段，并通过 API Server 试提交示例以及两份无效配置。此测试只验证准入。模型是否能解析、预算超限后选择哪个目标，需要另行验证运行时请求。

先安装上述 CRD，再安装或升级控制器。Helm 在 API 发现中检测到该类型后才授予控制器权限并启用监听。先升级代理以支持 Auto，再发布模型。检查 `kubectl -n agentgateway-system get enterpriseagentgatewaymodel adaptive -o yaml`，确认受管监听器的 `ResolvedRefs` 为 True 且代数与资源一致。模型中暂不支持的企业策略会阻止路由。

按[官方模型授权](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/models/about/#enterprise-model-policies)在 `EnterpriseAgentgatewayModel.spec.policies.authorization` 下配置角色。先[开启流量角色](../KUBERNETES.md)并部署绑定及维度。以下片段可与现有模型的 `policies.auth` 并列使用。

```yaml
spec:
  policies:
    authorization:
      action: Require
      roles:
        anyOf: [ai-user]
      policy:
        matchExpressions: ["request.method == 'POST'"]
```

直连路由与故障切换目标分别携带该模型自己的绑定。角色监听未启用时，引用角色的模型无法发布为可调用路由或可用的故障切换目标。授权表达式中的 `ent.has_role` 同样依赖角色监听。绑定删除后，无其他绑定授予该角色的请求将无法通过以上 Require。

从仓库根目录执行以下命令验证控制器翻译及真实代理。后一个测试使用独立的空 PostgreSQL 库、测试 xDS 服务和本地模拟推理端点，环境变量 `AGW_TEST_TENANT_DATABASE_URL` 必须指向可丢弃的库。

```sh
go test -count=1 ./controller/pkg/agentgateway/translator -run '^TestEnterpriseModel'
cargo build --locked -p agentgateway-app --features ui,schema
: "${AGW_TEST_TENANT_DATABASE_URL:?set a disposable PostgreSQL URL}"
AGENTGATEWAY_BIN="$PWD/target/debug/agentgateway" go test -count=1 -v ./controller/pkg/enterprise -run '^Test(AutoBudget|RetryModelBudget)Proxy$'
```

每次推理返回 110 tokens。两个 Degrade 和一个 Audit 的阈值均为 100，Block 为 220。Auto 在第二次请求从 premium 降至 standard，直连连续两次保留 gpt-4o-mini。两组的第三次请求均返回 429，上游未收到请求。

重试用例以 gpt-4o-mini 为客户端模型，先向 OpenAI 格式的 primary 发起请求。上游返回 503，代理切换到 secondary 的 backup 后成功。预算同时匹配 requestedModel、model 和 provider。检查管理端状态，只有最终条目扣除 110 tokens，后续无效密钥返回 401，超限返回 429，两次都不增加用量。

### 请求归属与计量对账

[官方自定义维度](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/customize/)使用 `config.standardAttributes`。本项目增加以下审计字段，不增加 YAML 或 CRD 字段。请求开始时固定会话表达式、维度及其版本，后续 Kubernetes 选模和预算检查沿用这份快照。日志导出端需要保留这些字段。同名 CEL 添加不会覆盖以下保留字段，仍可显式移除。

|访问日志字段|核对方式|
|---|---|
|`agw.dimensions.revision`|显式配置时为有效映射按键排序后的 UTF-8 紧凑 JSON 的 SHA-256，可用 [attributes.py](attributes.py) 核对。修改密钥元数据不会改变该版本。|
|`agw.metering.event_id`|启用计量且记录尝试时对应 `agw_usage_events.id`。用 `agw_charges.event_id` 查各次尝试。预算扣费的 `agw.ai.budgets.charges[].event` 是另一标识。|
|`agw.metering.scope`|计量归属为 `resolved` 或 `unresolved`。它表示是否存在可信租户映射，不能代替各预算维度的匹配结果。|

Standalone 仅变更维度映射时，已开始的请求继续用原表达式。若预算规则也已变更，尚未准入的旧请求会收到 503，客户端可以重试。已准入请求返回时，旧单位或旧周期的用量不会写入不兼容的新预算，历史使用记录仍按原归属计量。变更单位或周期前应先停止新流量，排空在途请求并完成写回。

使用上节的代理二进制和独立空库运行 `AGENTGATEWAY_BIN="$PWD/target/debug/agentgateway" go test -count=1 -v ./controller/pkg/enterprise -run '^TestIdentitySnapshotProxy$'`。测试使用固定的 Operator 虚拟密钥名、两代密钥和两个计费主体，不把凭据写入审计字段。报表使用请求当时的账本主体，不按当前目录重新分摊。不要将密钥、Authorization 或令牌原文配置为自定义日志字段或维度。

## 校验可选的 Identity Service 资源

按[官方安装说明](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/identity-service/setup/)在官方 CRD Chart 设置 `installIdentityConfigCRD=true`，升级时始终保留该值，以免 Helm 删除 CRD 和已有配置。未启用时默认不安装。这里独立验证两种渲染结果，不会更改集群或部署 Identity Service。

```bash
cache="$HOME/.cache/agw-contracts"
out="$(mktemp -d)"
helm template enterprise-agentgateway "$cache/enterprise-agentgateway-crds-v2026.12.2.tgz" \
  --namespace agentgateway-system --set installIdentityConfigCRD=true > "$out/crds.yaml"
python3 deploy/enterprise/contracts/verify.py "$out/reference" --cache "$cache" --compare "$out/crds.yaml" --identity
```

[samples/identity.yaml](samples/identity.yaml) 使用 `enterpriseagentgateway.solo.io/v1alpha1`，在服务安装空间内命名为 `default`。先替换示例域名、发行方、JWKS、受众和管理员声明。核对外部服务使用的 PostgreSQL 与 KEK Secret 引用，备份加密密钥和数据库。不要在样例中提交任何凭据。登录身份与上游 OAuth 授权独立。契约测试只向隔离的 API Server 提交样例，验证名称及非空受众约束，不会连接外部服务。
