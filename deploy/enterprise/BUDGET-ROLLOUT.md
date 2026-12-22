# Kubernetes 预算从 RLS 切换到 PostgreSQL

[官方执行流程](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/)和[安装步骤](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/setup/)适用于整个安装。新安装直接使用 [PostgreSQL](KUBERNETES.md#为受管-gateway-配置共享-postgresql-预算库)。已有 RLS 已弃用，先完成迁移再升级到移除 RLS 的版本。

## 准备旧环境和备份

以下沿用 [Kubernetes 部署](KUBERNETES.md) 的 agw-system 和 agw Release。先把控制器、代理和限流服务升级到包含本次切换支持的同一构建，仍使用原有后端。等待全部代理完成此次升级。确认三种 CRD 已建立、预算维度 ConfigMap 和目标策略均已配置，控制面仅开放认证的 TLS xDS。对于缺少 RateLimitConfig 的测试集群，可按[契约说明](contracts/README.md)生成并审查官方 CRD 后单独安装。

```bash
kubectl create -f "$AGW_CONTRACTS/crds/RateLimitConfig.json"  # 仅缺失时执行
kubectl wait --for=condition=Established --timeout=60s \
  crd/ratelimitconfigs.ratelimit.solo.io \
  crd/enterpriseagentgatewaybudgets.enterpriseagentgateway.solo.io \
  crd/enterpriseagentgatewaypolicies.enterpriseagentgateway.solo.io
```

### 按 GatewayClass 自动部署

根据[官方部署选择](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/setup/customize/extensions/choose/)和[限流架构](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/about/architecture/rate-limiting/)，自动模式下，同一 GatewayClass 的 Gateway 共用限流服务和缓存。不同类的内置缓存各自计数。若需要安装内所有类共用 PostgreSQL 预算，按下文迁移。仅为使用 PostgreSQL 预算无需安装 RLS。

自动模式使用默认的 `extensionDeployer.enabled=true` 和认证的 TLS xDS。除上述三种 CRD 外还需建立 EnterpriseAgentgatewayParameters。先安装 CRD 再升级控制面，让 Helm 发现 API。不要同时启用 Helm 手动安装的 rateLimiter 和 extCache。第一个受管 Gateway 使用该类时，控制器在自身命名空间创建工作负载。下面以默认名称为例，使用自定义类时替换 `class`。

```bash
kubectl wait --for=condition=Established --timeout=60s \
  crd/enterpriseagentgatewayparameters.enterpriseagentgateway.solo.io
chart=controller/install/helm/agentgateway
helm upgrade agw "$chart" -n agw-system --wait -f "$AGW_VALUES"
class=agentgateway
kubectl get gatewayclass "$class" -o jsonpath='{.spec.parametersRef}'
kubectl -n agw-system get deployments -l 'app in (rate-limiter,ext-cache)'
kubectl -n agw-system rollout status "deployment/rate-limiter-$class"
kubectl -n agw-system rollout status "deployment/ext-cache-$class"
kubectl get ratelimitconfigs.ratelimit.solo.io -A
```

仅在 GatewayClass 引用的 [EnterpriseAgentgatewayParameters](contracts/samples/parameters.yaml) 中设置 `spec.sharedExtensions`。保留原代理配置并使用实际命名空间。整个字段省略时默认部署两个预算组件。显式配置时建议同时写明 `ratelimiter.enabled` 和 `extCache.enabled`。受信控制器命名空间中的参数可以设置 `extCache.redis.url` 和 `extCache.auth.secretName` 使用已有 Redis，此时跳过内置缓存的检查。先核对外部 Redis 数据、凭证和连通性，再切换。停用内置缓存会清空旧计数。当前控制器仅管理这里的两个预算组件。

按类迁移时对每个类执行服务检查。保留旧服务直至全部代理完成滚动。若切换至 Helm 共享服务，按[官方切换说明](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/setup/customize/extensions/change/)在验证流量后人工清理旧资源。控制器不会迁移已有计数或自动接管同名服务。检查预算状态时，`Enforced` 代表已配置，实际执行还要通过带身份的模型请求及 Redis 或 PostgreSQL 用量核对。

### Helm 手动部署

本项目支持 Helm 显式安装共享服务。只在新建演练环境使用以下样例。将完整控制面参数和镜像版本保存在受保护的 values 文件中，保持现有 Secret 引用。旧安装保留原服务及 Redis 连接。内置 ext-cache 只在内存计数，重启会丢失数据，也不允许从外部导出快照。需要可恢复的旧计数时，预先使用支持快照的外部单机 Redis，按供应商流程创建加密快照并在隔离实例验证恢复。不要把 RLS 签名密钥、数据库 URL 或凭据贴到 Issue。

```bash
chart=controller/install/helm/agentgateway
helm upgrade agw "$chart" -n agw-system --wait -f "$AGW_VALUES" -f deploy/enterprise/contracts/rls.yaml
kubectl -n agw-system rollout status deploy/rate-limiter
kubectl get ratelimitconfigs.ratelimit.solo.io -A
kubectl get enterpriseagentgatewaybudgets.enterpriseagentgateway.solo.io -A
```

记录 Helm revision、镜像、受管 Gateway 和代理工作负载清单。安全备份原始配置、维度、预算和策略，记录当前用量与预算周期。冻结预算和维度变更，等待长响应完成。使用测试额度 100 Tokens 和返回 110 Tokens 的模型，首个响应应成功，下次 Block 返回 429。Audit 记录超额并放行。Redis 或限流服务不可用时请求放行，期间的扣费可能丢失。内部实现以微美元记账，正的小数向上取整，官方未公开内部精度和描述符编码。

## 保留旧服务并滚动

**先核对凭据访问范围。** 控制器会将 database.url 引用的凭据复制到所有受管 Gateway 所在的命名空间。回滚到 RLS 后，保留 URL 期间也会继续分发。请确认这些空间中能读取 Secret、创建 Pod 或修改工作负载的主体都可信，并使用专用的受限数据库账号。

准备全新的专用空库。预算用量从零开始，切换不会清空旧存储，复用已有库会读回仍有效的窗口。不要手动删除计数表或清空共享 Redis。先验证代理可达数据库，控制面可读源 Secret，再执行以下步骤。使用完整的旧服务参数，包含 rateLimiter.enabled 和原 Redis 配置。

```bash
chart=controller/install/helm/agentgateway
kubectl -n agw-system create secret generic agw-budget-postgres --from-file=url=/secure/agw-budget-url
# 第一步保留 RLS。先让全部控制器和原代理就绪，再切换。
helm upgrade agw "$chart" -n agw-system --reuse-values --wait \
  -f deploy/enterprise/contracts/postgres.yaml --set budgets.backend=rls
kubectl -n agw-system rollout status deployment/agw-agentgateway --timeout=180s
# 检查每个 Gateway 的数据库 Secret 和代理滚动状态，确认旧控制器已退出
# 第二步切换新代理的启动后端
helm upgrade agw "$chart" -n agw-system --reuse-values --wait --set budgets.backend=postgres
kubectl get gateways.gateway.networking.k8s.io -A
kubectl get deploy,ds -A -o json | jq -r '
  .items[] | . as $w | .spec.template.spec.containers[] | select(.name=="agentgateway") |
  [$w.metadata.namespace,$w.kind,$w.metadata.name,([.env[]? | select(.name=="BUDGET_BACKEND").value][0] // "missing")] | @tsv'
```

逐一对照原始清单。每个受管工作负载的 BUDGET_BACKEND 都应为 postgres。按[连接和轮换检查](KUBERNETES.md#为受管-gateway-配置共享-postgresql-预算库)核对每个目标 Secret 和工作负载，确认所有旧 Pod 均已退出。Helm 的 --wait 不会等待动态生成的代理。OnDelete 更新策略需要按运维流程逐个替换 Pod。

多副本控制面必须分两步切换。若收到与启动后端冲突的单后端策略，代理会拒绝更新并保留上次有效策略。首次启动时没有旧策略可保留，遇到 budget backend mismatch 应暂停切换、检查控制面版本并停止向未就绪代理发送流量。

滚动时旧代理继续读写 Redis，新代理只读写 PostgreSQL。控制器保留已有 RateLimitConfig，不再读取或更新它们，旧限流服务仍会读取。保留旧服务、签名 Secret 和 TLS 证书直到所有旧代理退出。旧代理失去 xDS 后短期凭据会过期，期间检查失败会放行。两套计数不会相互同步。严格控制超额时，在切换窗口暂停业务流量。

验证日志出现 `xDS budget enforcement backend` 和 `database (BUDGET_BACKEND=postgres)`，且初始化成功。测试前在空库查询 `SELECT count(*) FROM budget_usage WHERE used_amount > 0` 应为零。依次发送同一模型两次请求，核对 200 和 429。等待同步后按单位查询 `SELECT unit, used_amount FROM budget_usage`。一个全局条目和一个模型条目同时命中时，各增加 110。若 RLS 仅用于预算且不再需要回滚，按变更流程从 Helm values 关闭 rateLimiter 和专用 extCache。关闭内置缓存会丢失旧计数。不要主动删除 RateLimitConfig，删除所属预算时 Kubernetes 会回收。

## 回滚与复现

若旧服务完好且尚未清理，先暂停流量，确认 Redis、证书和 RLS 就绪，记录新库已产生的用量。保留 database.url 直到最后一个 PostgreSQL 代理退出。指定下面的后端重新滚动，逐个确认 BUDGET_BACKEND=rls 和原有 Block 行为，再按需撤销数据库 URL。回接原 Redis 会恢复未过期的旧窗口，不合并新库用量。若旧缓存丢失，先恢复已验证快照或获得重置额度的业务确认。

```bash
helm upgrade agw "$chart" -n agw-system --reuse-values --set budgets.backend=rls --wait
```

在隔离测试环境使用空 PostgreSQL 和专用 Redis，配置好契约与 envtest 后执行以下测试。测试代理经回环 xDS 接收策略，使用真实 TLS gRPC、Redis 和 PostgreSQL，模型返回固定用量。GC 测试需与 API Server 匹配的 kube-controller-manager。以上测试不覆盖真实集群调度和网络策略。

```bash
cargo build --locked -p agentgateway-app --features ui,schema
export AGENTGATEWAY_BIN="$PWD/target/debug/agentgateway"
: "${AGW_TEST_TENANT_DATABASE_URL:?}" "${AGW_TEST_REDIS:?host:port}" "${AGW_CONTRACTS:?}" "${KUBEBUILDER_ASSETS:?}" "${AGW_TEST_KUBE_CONTROLLER_MANAGER:?}"
go test -v -count=1 ./controller/pkg/enterprise -run '^Test(RLSProxy|RLSController|BudgetGarbageCollection|RateLimitWatch)$'
go test -v -count=1 ./controller/pkg/deployer -run '^TestProxyDatabase$'
```
