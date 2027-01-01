# Agentgateway 企业版安装与发布指南

本文档面向基于 `dev` 分支发布的企业版镜像与 OCI Helm Chart，涵盖 **Kubernetes（Gateway API + Operator + 共用 UI）** 与 **Standalone（Docker Compose / Helm）** 两种部署方式，以及按日期版本打 RC / 正式版标签的发布流程。

> 详细运维与功能说明请参阅：[人员目录与 Standalone 部署](README.md) · [Kubernetes 深度部署与 OIDC 配置](KUBERNETES.md) · [预算迁移](BUDGET-ROLLOUT.md) · [压测与验收清单](ACCEPTANCE.md)

---

## 1. 版本规范与发布产物

企业版从 `dev` 分支通过 Git 标签发布（不合入 `main`，不覆盖 `latest`），采用符合 SemVer 2.0 的日期版本号（月、日不带前导零）：

- **RC 预发布标签**：`enterprise-v<YYYY>.<M>.<D>-rc.<N>`（示例：`enterprise-v2026.12.31-rc.1`）
- **正式发布标签**：`enterprise-v<YYYY>.<M>.<D>`（示例：`enterprise-v2026.12.31`）
- **对应 Helm Chart 版本**：去掉 `enterprise-v` 前缀（示例：`2026.12.31-rc.1`），Chart 内 `appVersion` 自动注入完整镜像标签。

每次发布会在 GHCR 产出 **3 个 Linux amd64 容器镜像** 与 **4 个 OCI Helm Chart**：

| 产物类型 | 仓库地址 | 用途 |
| --- | --- | --- |
| 镜像 | `ghcr.io/rambow-cloud/agentgateway:<TAG>` | 数据面代理与 Standalone 管理 UI |
| 镜像 | `ghcr.io/rambow-cloud/agentgateway-controller:<TAG>` | 原生 Gateway API 控制器 |
| 镜像 | `ghcr.io/rambow-cloud/agentgateway-enterprise:<TAG>` | 企业 CRD Operator 与共用 React 管理 UI |
| Helm Chart | `oci://ghcr.io/rambow-cloud/charts/agentgateway-crds` | Gateway / Agentgateway CRD 定义 |
| Helm Chart | `oci://ghcr.io/rambow-cloud/charts/agentgateway` | 原生控制面与数据面管理 |
| Helm Chart | `oci://ghcr.io/rambow-cloud/charts/agentgateway-enterprise` | 企业 Operator、管理 UI、维度与遥测初始化 |
| Helm Chart | `oci://ghcr.io/rambow-cloud/charts/agentgateway-standalone` | Kubernetes 中运行 Standalone 模式 |

若 GHCR 包为私有，请先使用具备 `read:packages` 权限的令牌登录：

```bash
echo "$GHCR_TOKEN" | docker login ghcr.io -u "$GHCR_USER" --password-stdin
echo "$GHCR_TOKEN" | helm registry login ghcr.io -u "$GHCR_USER" --password-stdin
```

---

## 2. Kubernetes 快速安装（OCI Helm Chart）

### 前置要求

- Kubernetes 集群（含支持 `NetworkPolicy` 的 CNI 与默认 `StorageClass`）
- `kubectl`、`helm`（v3.14+ / v4）
- 独立 PostgreSQL 17（用于预算用量、人员目录与临时额度申请）
- （可选）ClickHouse（用于 Dashboard 流量汇总、Tracing 与 Spend 成本分析）
- （可选）企业 OIDC IdP（开启管理 UI 时必填，需 HTTPS 入口与 TLS 证书）

### 第一步：安装 Gateway API 标准 CRD 与核心控制面

```bash
export REGISTRY=ghcr.io/rambow-cloud
export TAG=enterprise-v2026.12.31-rc.1
export CHART_VERSION=2026.12.31-rc.1
export NS=red

# 1. 安装 Gateway API v1.7.0 标准 CRD
kubectl apply --server-side -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.0/standard-install.yaml

# 2. 安装 agentgateway CRD 与控制面
helm upgrade --install agw-crds "oci://${REGISTRY}/charts/agentgateway-crds" \
  --version "$CHART_VERSION" \
  -n agw-system --create-namespace --wait

helm upgrade --install agw "oci://${REGISTRY}/charts/agentgateway" \
  --version "$CHART_VERSION" \
  -n agw-system --wait \
  --set-string image.registry="$REGISTRY" \
  --set-string image.tag="$TAG" \
  --set-string controller.image.repository=agentgateway-controller \
  --set-string proxy.image.repository=agentgateway

kubectl wait --for=condition=Accepted gatewayclass/agentgateway --timeout=120s
```

### 第二步：安装企业 Operator（默认仅开启 CRD 调谐）

```bash
kubectl create namespace "$NS" --dry-run=client -o yaml | kubectl apply -f -

helm upgrade --install access "oci://${REGISTRY}/charts/agentgateway-enterprise" \
  --version "$CHART_VERSION" \
  -n "$NS" --wait \
  --set budgetDimensions.enabled=false \
  --set-string image="${REGISTRY}/agentgateway-enterprise:${TAG}"

kubectl -n "$NS" get deploy
```

### 第三步（可选）：开启共用管理 UI、外部 OIDC 与成本管理

1. 准备覆盖 `access-ui.<NS>.svc` 的 TLS Secret（例如 `access-ui-tls`）与后端 OIDC 客户端 Secret（`ui-oidc`，键名 `clientSecret`）。
2. 升级 release 开启 UI、限制 `watchNamespaces` 并按需开启成本管理：

```bash
kubectl -n "$NS" create secret generic ui-oidc \
  --from-file="clientSecret=${BACKEND_SECRET_FILE:?}"

helm upgrade --install access "oci://${REGISTRY}/charts/agentgateway-enterprise" \
  --version "$CHART_VERSION" \
  -n "$NS" --wait \
  --set budgetDimensions.enabled=false \
  --set-string image="${REGISTRY}/agentgateway-enterprise:${TAG}" \
  --set ui.enabled=true \
  --set ui.features.costManagement=true \
  --set-string tlsSecret=access-ui-tls \
  --set-string "ui.kubernetes.watchNamespaces[0]=${NS}" \
  --set-string ui.oidc.issuer="${BACKEND_ISSUER:?}" \
  --set-string ui.oidc.clientId="${FRONTEND_CLIENT_ID:?}" \
  --set-string ui.backend.oidc.clientId="${BACKEND_CLIENT_ID:?}" \
  --set-string ui.backend.oidc.secretRef=ui-oidc

kubectl -n "$NS" rollout status deploy/access-ui
```

> 生产上线前建议按 [KUBERNETES.md](KUBERNETES.md#直接连接外部-oidc) 使用 `deploy/enterprise/contracts/check_oidc.py` 做离线预检，并在反代中保留原始 `Host` 头；如需严格限制登录回调主机，可在 `ui.backend.extraEnvs` 中配置 `OIDC_ALLOWED_HOSTS`。

### 第四步（可选）：初始化遥测与临时额度表结构

- **ClickHouse 遥测表（Dashboard 慢路由 / Spend 成本分析 / CSV 导出）**：
  - 迁移 SQL：[telemetry/migrations/0001_otel_tables.sql](telemetry/migrations/0001_otel_tables.sql)
  - 可在 Helm 中配置 `ui.backend.clickhouse.*`（或外置 `ui.clickhouse.external.*`）并配合 [clickhouse-init.yaml](../../controller/install/helm/agentgateway-enterprise/templates/clickhouse-init.yaml) 初始化表结构。
- **临时配额申请与审批表（Quota Requests）**：
  - 迁移 SQL：[directory/quota_requests.sql](directory/quota_requests.sql)，导入至 PostgreSQL 目标数据库即可启用临时额度申请、审批委托、并发乐观锁决策与临时额度生效。
- **预算阈值告警通知（Webhook / Slack）**：
  - 默认禁止访问内网/回环地址以防 SSRF；如需允许特定企业内部 Webhook 域名，请在网关运行环境显式配置 `AGENTGATEWAY_NOTIFICATION_ALLOWED_HOSTS`（逗号分隔主机名）。

---

## 3. Standalone 快速安装

### 3.1 本地 Docker Compose 快速体验（自带 PostgreSQL + Dex）

```bash
cd deploy/enterprise
export GATEWAY_IMAGE=ghcr.io/rambow-cloud/agentgateway:enterprise-v2026.12.31-rc.1
chmod 644 dex.yaml gateway.yaml
./init.sh
docker compose up -d --wait --wait-timeout 120
docker compose ps
```

- 管理控制台：`http://localhost:4100/ui/access/directory`（演示账号 `admin@example.test`，随机密码位于本机 `0600` 权限 `.env` 的 `ADMIN_PASSWORD`）
- 推理数据端口：`http://127.0.0.1:4000`

### 3.2 生产 Docker Compose（外部 OIDC IdP + PostgreSQL 17）

```bash
cd deploy/enterprise
umask 077 && cp -n .env.example .env.external
# 编辑 .env.external：填入 GATEWAY_IMAGE、数据库连接串、OIDC 客户端与 ADMIN_SUBJECT 等
chmod 644 external.yaml
chmod 600 .env.external
docker compose --env-file .env.external -f compose.external.yaml config --quiet
docker compose --env-file .env.external -f compose.external.yaml up -d --wait
```

详细接入步骤、HTTPS 反向代理要求、SCIM 2.0 同步与离职核查清单见 [README.md](README.md#外部身份和数据库)。

### 3.3 Kubernetes 中使用 Standalone Chart

```bash
export REGISTRY=ghcr.io/rambow-cloud
export CHART_VERSION=2026.12.31-rc.1

helm upgrade --install agw-standalone "oci://${REGISTRY}/charts/agentgateway-standalone" \
  --version "$CHART_VERSION" \
  -n agw-standalone --create-namespace --wait \
  --set-string image.registry="$REGISTRY" \
  --set-string image.repository=agentgateway
```

---

## 4. 升级、回滚与校验建议

1. **升级前备份**：记录当前已部署的镜像与 Chart `sha256` 摘要，备份 PostgreSQL、YAML 配置和 Kubernetes Secret/CRD。
2. **固定版本摘要**：生产环境优先使用每次 GitHub Release 中附带的 `digests.txt` 与 `chart-digests.txt` 固定版本。
3. **CRD 升级**：Helm 默认不会自动覆盖集群中已存在的 CRD，升级版本前请先审查并显式更新 `agentgateway-crds` 与 `agentgateway-enterprise/crds`。
4. **先验证再切流**：优先使用 `-rc.<N>` 预发布版本在隔离测试环境验证网关数据面、权限隔离、预算扣减与 UI 入口，通过后再基于同一验证过的提交打正式日期标签。

---

## 5. 从 `dev` 分支发布新版本（CI 自动发布 / 本机发布）

### 5.1 通过 GitHub Actions 自动构建、验收并发布

推送符合规则的标签到远端，自动触发 [.github/workflows/enterprise-images.yml](../../.github/workflows/enterprise-images.yml)（完整执行三镜像构建、四 Chart lint/打包、Compose + Playwright 冒烟、`kind` 集群验收、GHCR 推送与回拉校验、GitHub Release 创建）：

```bash
git fetch origin dev
git log -1 origin/dev

# 发布 RC 版本（自动标记 GitHub Pre-release）
git tag enterprise-v2026.12.31-rc.1 origin/dev
git push origin refs/tags/enterprise-v2026.12.31-rc.1

# 验收通过后发布正式版本
git tag enterprise-v2026.12.31 origin/dev
git push origin refs/tags/enterprise-v2026.12.31
```

### 5.2 在本机 Linux amd64 机器手工构建与推送

```bash
export IMAGE_PREFIX=ghcr.io/rambow-cloud
export IMAGE_TAG=enterprise-v2026.12.31-rc.1

deploy/enterprise/images.sh build
deploy/enterprise/charts.sh package

# 登录后推送并回拉校验摘要
deploy/enterprise/images.sh push
deploy/enterprise/charts.sh push
```
