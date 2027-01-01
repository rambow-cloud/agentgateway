# 企业网关部署与人员管理

[企业版原始配置、CRD 与隔离验收](contracts/README.md)

| 目标 | 从这里开始 | 管理入口 |
| --- | --- | --- |
| 使用已发布镜像与 OCI Helm Chart 快速安装或打标签发布 | [快速安装与发布指南](INSTALL.md) | Standalone / Kubernetes 共用管理界面 |
| 本机从零体验人员管理 | [本地环境](#本地环境) | http://localhost:4100/ui/access/directory |
| 接入公司 IdP 和 PostgreSQL | [外部身份和数据库](#外部身份和数据库) | 公司域名下的 /ui/access/directory |
| LDAP、AD 和多身份源登录 | [企业目录](DIRECTORY.md) | Dex 身份源选择页 |
| 在集群运行同一套人员目录 | [Standalone Helm](../../examples/standalone-rbac/README.md) | 单独配置 OIDC 管理监听器 |
| 用 Kubernetes 管理路由、虚拟密钥和预算 | [Gateway API 部署](KUBERNETES.md) | 按命名空间启用共用管理界面 |

人员目录使用 Standalone 的 YAML 基线和 PostgreSQL。Gateway API 模式由 Kubernetes 保存资源，PostgreSQL 记录用量。两种模式请使用独立的数据库、身份配置和密钥。安装 Operator 不会自动导入 Standalone 人员目录。

## 构建和发布

已有镜像可跳至下一节。以下命令从仓库根目录运行。准备 Linux、Git、Docker Engine、Buildx 和 Compose v2、Bash、jq、OpenSSL、编译工具链、CMake、Clang、pkg-config、Rustup、Node 26.15 和 Go 1.27.5。Rust 版本由 rust-toolchain.toml 指定。可用以下命令安装 Ubuntu 上的编译依赖和仓库锁定的 pnpm。

```bash
sudo apt-get update
sudo apt-get install -y build-essential cmake clang pkg-config libssl-dev jq openssl
rustup show active-toolchain
npm install -g "$(node -p 'require("./ui/package.json").packageManager')"
docker info
docker compose version
deploy/enterprise/images.sh build
```

构建会嵌入前端，并生成三个本机架构的非 root 镜像。默认使用优化的 quick-release，开发机可用 `PROFILE=dev deploy/enterprise/images.sh build`。镜像使用 Debian 13 的 glibc 运行库，建议在 Ubuntu 24.04 构建。脚本会检查网关的版本与提交号，并启动两个控制器的帮助命令。

| 本地镜像 | 用途 |
| --- | --- |
| local/agentgateway:local-dev | Standalone 或 Gateway API 数据面，包含管理 UI |
| local/agentgateway-controller:local-dev | 原生 Gateway API 控制器 |
| local/agentgateway-enterprise:local-dev | 企业 CRD 调谐与可选的共用 React UI 服务 |

[Enterprise images 工作流](../../.github/workflows/enterprise-images.yml) 在 GitHub 标准 Linux amd64 运行器执行。先在 Actions 手动运行验证，手动运行不会推送。正式发布前确认仓库允许 Actions 写入 Packages，已有同名包需要给此仓库写权限。选取已审核并通过测试的 dev 提交创建新标签。打标签不会把 dev 合入 main。支持按日期版本及 RC 标签（符合 SemVer 2.0，月/日不带前导零），例如以下命令**会触发发布**，请先把示例版本换成尚未使用的版本。

```bash
git fetch origin dev
git log -1 origin/dev
git tag enterprise-v2026.12.31-rc.1 origin/dev
git push origin refs/tags/enterprise-v2026.12.31-rc.1
```

仅 `enterprise-v<主>.<次>.<补丁>` 或 `enterprise-v<主>.<次>.<补丁>-rc.<N>` 标签触发这条发布路径（例如 `enterprise-v2026.12.31-rc.1` 或 `enterprise-v2026.12.31`）。三个镜像先构建、四个 Helm Chart（`agentgateway`、`agentgateway-crds`、`agentgateway-enterprise`、`agentgateway-standalone`）完成 lint 与打包，在临时 PostgreSQL 和 Dex 上通过登录与人员管理验收，再通过 [kind 集群测试](KUBERNETES.md#自动验收) 后推送镜像到 `ghcr.io/<仓库所有者>/<镜像名>:<标签>` 并推送 Chart 到 `oci://ghcr.io/<仓库所有者>/charts/<chart名>:<去掉enterprise-v前缀的版本>`。工作流会回拉校验镜像与 Chart 摘要一致，不覆盖 latest，并自动创建对应 GitHub Release（`-rc.` 标签标记为 Pre-release）。仅在镜像和 Chart 均推送成功且产出 `enterprise-image-digests` 与 `enterprise-chart-digests` 工件后投产。推送中断时可能只有部分工件存在，请勿混用版本。私有包需先用具有 read:packages 的凭据登录 GHCR。正式环境优先按摘要拉取。

遇到 GHCR 返回 `unknown blob` 时，工作流等待 5、15、30、60 秒后重试同一镜像或 Chart。推送或回拉核验失败时，工作流仍会失败，并尝试将三个已测试的镜像和 Chart 归档保存为 `enterprise-tested-images` 工件，保留三天供排查。只有完整的 `enterprise-image-digests` 与 `enterprise-chart-digests` 工件可用于确认发布成功。

### 离线搬运本地开发镜像

在有 Docker 和本地镜像的构建机上运行以下命令。镜像包不包含密码、业务数据和第三方依赖镜像。完全离线的机器还需提前准备 postgres:17-alpine、ghcr.io/dexidp/dex:v2.44.0 和 httpd:2.4-alpine。

```bash
docker save local/agentgateway:local-dev local/agentgateway-controller:local-dev local/agentgateway-enterprise:local-dev | gzip -1 > enterprise-linux-amd64-dev.tar.gz
sha256sum enterprise-linux-amd64-dev.tar.gz > enterprise-linux-amd64-dev.tar.gz.sha256
```

将两个文件一同复制到目标 amd64 主机，执行以下命令，然后从同一提交的仓库运行本地环境。

```bash
sha256sum -c enterprise-linux-amd64-dev.tar.gz.sha256
docker load -i enterprise-linux-amd64-dev.tar.gz
```

## 本地环境

本节使用本机镜像。使用已发布的镜像时，在首次初始化前导出 `GATEWAY_IMAGE`，例如 `ghcr.io/rambow-cloud/agentgateway:enterprise-v1.0.0`。运行时只需 Docker Compose v2、Bash、OpenSSL 和 curl，首次启动需下载 PostgreSQL、Dex 与生成密码哈希的 httpd 工具镜像。

```bash
cd deploy/enterprise
# 此处仅调整仓库中的公开模板。凭据只放在 .env 中。
chmod 644 dex.yaml gateway.yaml
./init.sh
docker compose up -d --wait --wait-timeout 120
docker compose ps
curl -s -o /dev/null -w '%{http_code}\n' http://localhost:4100/api/config/access
```

预期匿名请求返回 302。若刚启动时返回 000，等待数秒再试。浏览器使用 **localhost** 打开 [人员管理](http://localhost:4100/ui/access/directory)，点击 Sign in with SSO。用户名为 `admin@example.test`，随机密码保存在本机权限 0600 的 `.env` 中的 `ADMIN_PASSWORD`。请勿把该文件、完整 Compose 渲染结果或浏览器令牌提交到仓库。脚本再次运行会保留原凭据。Dex 仅用于本机登录，唯一的演示管理员已通过不可变 sub 绑定。

仅向宿主机回环地址映射 4000、4100、5556。网关与 Dex 共享网络命名空间，使双方看到的 issuer 一致。不要把这套测试身份服务对外开放。远程 Linux 主机可通过 SSH 把上述三个端口转发到本地同名端口。宿主机应为可信单用户环境。

### 第一次入职和发钥

1. 打开 **Access → Users & roles → Organizations → Add organization**。填 ID 为 north，名称为 North，在 Allowed models 输入 `team/*` 后回车。管理员和成员可先留空。
2. 在 north 下选 **Add workspace**。填 ID 为 engineering，名称为 Engineering，Allowed models 输入 `team/fast` 并回车。
3. 打开 **Users → Onboard people**。选 north / engineering。从表格粘贴两列，第一列填身份提供商的 sub，第二列填显示名。以下两行中间为制表符。演示身份可用于发钥，实际登录仍需 IdP 里有这些主体。

```text
alice	张三
bob	李四
```

4. 选 Developer 并明确授予 `team/fast`，回车后保存。每批 1–100 人，现有人员的显示名必须匹配。重复成员、停用账号、格式错误或版本冲突会拒绝整批写入。已经存在的成员请用 Memberships 编辑。Viewer 也可被单独授予模型，留空才表示不允许调用。
5. 在 **Memberships** 找到 alice，点击 **Issue key**，输入名称，复制仅展示一次的密钥。在 Bash 执行下列命令，预期仅返回 team/fast。这个检查不调用模型供应商。

```bash
read -rsp 'Personal key ' CLIENT_KEY
echo
curl -fsS http://localhost:4000/v1/models -H "Authorization: Bearer $CLIENT_KEY"
unset CLIENT_KEY
```

默认 OPENAI_API_KEY 为 unused。需要真实推理时，通过安全渠道在本地 `.env` 写入有效密钥，再运行 `docker compose up -d --wait`。真实推理会产生供应商费用。

### 暂停、恢复和离职

平台管理员在 Users 搜索姓名或 sub，查看状态和影响范围。普通管理员只能操作授权范围内的成员。平台管理员名单由 YAML 管理，需先移除静态管理员并重启全部实例才能对该主体执行停用或离职。

- **Suspend** 禁止访问管理 API、创建或修改个人密钥，并使该用户在所有组织的模型列表为空。已发密钥和角色保留。已加载旧配置的断连副本可能继续服务，紧急撤权还需要在入口隔离流量。
- **Resume** 解冻账号，保留的授权立即重新生效。恢复之前复查角色、密钥和 IdP 组。
- **Offboard** 核对组织、工作空间和密钥数量，输入准确 sub 确认。一次事务撤销所有数据库个人密钥、组织管理员和成员资格、工作空间绑定，保留停用档案和审计。恢复该档案不会还原删除的密钥和授权。YAML 声明的密钥须先从所有副本的基线移除，否则配置验证会阻止离职。
- **离职清单** 还应在 IdP 禁用账号并撤销会话，检查独立 HTTP/MCP 流量策略、组授权、外部供应商密钥和 Kubernetes RBAC。完成后在 **Access reviews → Offboarding** 逐项确认身份源和会话、Kubernetes RBAC、独立流量策略和密钥。确认只记录人工核验结果。三项全部确认后才能执行 Resume，确认本身不会解冻账号。在 Audit log 核对目标、结果和版本，批量入职按人记录并共享请求 ID。确认各副本 appliedDatabaseGeneration 一致，在每个入口验证旧钥返回 401。

### 自动验收和持久化

有 Node 和 UI 依赖时，可在本目录执行下列脚本。每次会新建一个随机 lab 组织、测试用户和撤权记录，只用于隔离环境。check.sh 另需 Helm 和构建命令生成的 target/enterprise/agentgateway。只拉取镜像时可跳过 check.sh，或通过 AGENTGATEWAY_BIN 指向相同版本的本机二进制。校验会访问本机 Dex 的 OIDC 发现端点。

```bash
../../ui/node_modules/.bin/playwright install chromium
node smoke.cjs
./check.sh
docker compose restart gateway
```

重新登录后核对组织、用户状态与审计。停止使用 `docker compose down`，保留命名卷和 .env。再次执行启动命令恢复。不要用 down -v 处理升级或登录故障。

## 外部身份和数据库

已有混合存储的实例可选择[升级共享目录表](directory/README.md)。

生产接入从独立的 [外部配置](external.yaml) 和 [Compose 文件](compose.external.yaml) 起步。需要专用 PostgreSQL 17 数据库，数据库账号需要初始化表和迁移的权限。使用有证书校验的连接和私有网络。先准备可信 HTTPS 反向代理，将管理域名下所有路径转发到 127.0.0.1:4100，保留原始 Host 及请求路径。单独保护数据端口 4000。不要转发管理员端口。

1. 在 IdP 创建机密 OIDC 客户端，启用授权码流程，允许 openid、profile、email。登记精确回调地址，例如 https://console.example.com/oauth/callback。确认网关与浏览器均可访问 issuer 及其发现文档。
2. 在本目录执行 `umask 077 && cp -n .env.example .env.external`。填写独立数据库 URL、供应商密钥、客户端参数、管理员的实际 sub、网关镜像及随机会话密钥。用 `openssl rand -hex 32` 生成一次会话密钥，所有副本保持一致。连接串里的特殊字符应做 URL 编码。生产使用部署平台的密钥管理。禁止沿用本机 Dex 数据库，该目录绑定原 issuer。
3. 停止占用相同端口的本地环境，清除 shell 中同名变量，运行以下命令。

```bash
chmod 644 external.yaml
chmod 600 .env.external
docker compose --env-file .env.external -f compose.external.yaml config --quiet
docker compose --env-file .env.external -f compose.external.yaml up -d --wait
docker compose --env-file .env.external -f compose.external.yaml logs --tail 50 gateway
```

4. 从管理域名访问 /ui/access/directory。分别用管理员、普通用户和无授权身份验证角色边界。外部示例为单网关起点，多副本、审批发布、预算和归档按 [Standalone 手册](../../examples/standalone-rbac/README.md) 增配。启用计量后每副本独立挂载持久化 outbox。

## 排障与回退

| 现象 | 优先检查 |
| --- | --- |
| 配置文件 Permission denied | 非 root 容器必须可读公开 YAML。使用 umask 077 或切换分支后检查模板文件权限。勿放宽密钥文件权限 |
| 容器无法启动 | 查看对应服务日志，核对镜像架构、私有包拉取权限、数据库可达性和 YAML 文件读权限 |
| Dex 不健康或登录循环 | 检查 5556 是否被占用、代理是否绕过 localhost、回调和 issuer 字符串是否完全相同。不要混用 127.0.0.1 与 localhost 登录 |
| 登录成功却没有管理按钮 | 检查已验证 token 的 iss、sub 和 YAML admins。显示名或邮箱不等同于 sub |
| 保存返回 412 或 409 | 重新获取目录和最新配置版本，再确认操作。不要重放过期表单 |
| 模型列表为空 | 检查暂停状态和组织、工作空间、成员、密钥四层模型限制 |
| 旧钥仍能调用 | 检查实例同步、投影文件、数据库版本与入口负载均衡。先摘除失联副本 |

升级前记录镜像摘要，备份 PostgreSQL、YAML、密钥版本和独立审计检查点。在隔离副本验证新镜像和撤权后再切换。回退前确认旧版理解当前目录格式及停用语义。含有 suspended 字段的目录与本次改动之前的严格反序列化版本不兼容。禁止为回退直接删除该字段或把失去停用能力的旧版投入服务。详见[灾备手册](../../examples/standalone-rbac/OPERATIONS.md)。

## 部门与用户组

升级已有部署时，先升级所有读写副本并核对配置同步状态，再创建首个部门或组。旧版本无法读取含有 groups 的目录，会继续使用上一次成功加载的权限。回滚到旧版前需移除组并核对原有直接授权。

在 **Organizations** 中先把用户加入组织，再用 **Add group** 创建部门或用户组。部门可作为父级，最多 32 层。用户组可挂到部门下，成员可以同时属于多个组。只有平台或该组织的管理员能读取和维护完整名单。组织管理员无法通过移动部门给自己新增权限。

例如为研发部添加工作空间 engineering 的 Developer 角色，指定模型 team/fast，再将应用组挂到研发部下。在 **Departments & groups** 展开研发部，将组织成员加入应用组。成员可以在 **Memberships** 查看生效角色并签发个人密钥。

直接授权和各级继承授权取最高管理角色，模型取明确授权的并集，再受组织和工作空间上限约束。管理角色本身不授予模型。编辑成员只修改直接授权。删除部门前先移动其子级。移出最后一个授权来源会在同一次数据库提交中撤销对应工作空间的个人密钥。文件中定义的密钥需要先由部署管理员移除。停用保留组关系，离职清理所有组关系。

Standalone 部署在 Kubernetes 中时使用相同目录。Gateway API 模式沿用命名空间、Kubernetes RoleBinding 和 EnterpriseAgentgatewayRBACPolicy，管理访问通过企业 IdP 的组映射。上述人员目录不会自动向集群发放管理权限或流量密钥。

## 按组织同步人员和组

平台管理员在 **Organizations → Edit → SCIM service subject** 中填写身份源分配给同步服务的独立、不可复用的 sub。清空后立即停止该组织的同步。该服务账号不能作为目录用户。使用配置了 JWT 验证、固定 issuer、受众和 JWKS 的管理监听器，通过 HTTPS 传入该服务的短效 Bearer 令牌。不要向同步平台开放本地 admin 端口。所有副本先升级到支持 SCIM 的版本。

以组织 red 为例，基础地址为 `https://gateway.example.org/api/scim/red/v2`。每个同步账号只配置给其负责的组织。用户的 userName 必须映射到登录时相同的不可变 sub。已有本地用户不会被自动接管。以下仅展示请求体。使用 `application/scim+json` 并从创建响应读取服务端分配的 id。

1. 向 `/Users` 发送 POST，内容为 `{"userName":"employee-sub","displayName":"Alice","externalId":"HR-100","active":true}`。
2. 向 `/Groups` 发送 POST，内容为 `{"displayName":"Engineering","members":[{"value":"用户的 SCIM id"}]}`。
3. 在 **Departments & groups** 编辑带 SCIM 标记的组。组织管理员负责上级部门、角色和模型权限。名称和成员由同步服务管理。新组没有授权。
4. 调岗时通过 PUT 更新 `/Groups/{id}` 的完整成员，或通过 PATCH 增删 members。离职时向 `/Users/{id}` 发送 PATCH，内容为 `{"Operations":[{"op":"replace","path":"active","value":false}]}`。该组织的成员关系和工作空间角色会移除，关联数据库密钥同步撤销。重新启用后需要重新分组。其他组织、外部会话及集群授权需独立处理。

接口实现 SCIM 2.0 常用子集。支持用户和组的列表、单项读取、创建、替换、删除，支持 active、displayName、emails 和 members 的常用 PATCH 操作。增删组成员时使用 path 为 members 或成员过滤表达式，add 不支持省略 path。SCIM active 表示组织成员资格，平台停用独立生效，修改姓名不会恢复登录。列表支持 startIndex、count 和 userName、displayName、externalId、id 的字符串 eq 查询。重复创建返回 409，重试前查询现有记录。已有组新增成员必须带 If-Match，其他写入也建议携带。暂不支持批处理、嵌套组及完整的服务发现。Gateway API 模式仍在集群身份源配置同步，不能通过该接口变更 Kubernetes RBAC。

#### SCIM 冲突与重试

对已有组新增成员（包括 PUT 替换和 PATCH 追加）时，先 GET 该组，再用响应中的 ETag 或 meta.version 发送 If-Match 请求头。令牌带双引号和 W/ 前缀，例如 `If-Match: W/"42"`。缺少版本返回 428，版本过旧返回 412。该版本对应整个目录。出现冲突应读取 IdP 最新状态和目标组再计算差异，不能把旧消息直接换上新版本重发。成员只接受本组织 SCIM Users 返回的 id，重复或不存在的成员返回 400。移除组成员不会撤销独立的本地绑定。查询审计中的组织、SCIM 资源 id、请求 id 和状态码定位失败。

通过 PATCH 更新邮箱可使用 `{"Operations":[{"op":"replace","path":"emails","value":[{"value":"user@example.org","type":"work","primary":true}]}]}`。同一用户最多一个首选地址。邮箱仅是对应组织的 SCIM 资料，不能作为用户标识或授权依据。PUT 按完整资料替换，省略 emails 会清空它。存储层将保留目录历史版本，需对数据库和备份按人员信息实施访问控制。首次写入邮箱前升级所有读写实例，旧版本无法读取新资料。

此目录接口是项目扩展。参考 [RFC 7643](https://www.rfc-editor.org/rfc/rfc7643.html#section-4.1.2) 和 [RFC 7644](https://www.rfc-editor.org/rfc/rfc7644.html#section-3.12)。Kubernetes 使用共享目录时，IdP 应访问管理网关的 SCIM 地址，浏览器适配器不转发 SCIM 凭据。官方 [OIDC 组映射](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/identity-providers/) 独立生效。

## 成员邀请与临时授权

在 **Workspaces → Invite** 填写收件人的身份 subject。平台管理员可以邀请新成员，组织管理员可邀请本组织已有人员。收件人用同一身份登录，在 **Requests** 核对角色、模型和时长后接受。邀请只在站内显示，不发送邮件。组织成员也可以在 **Requests → Request access** 输入组织和工作空间 ID 发起申请，等待另一位组织或平台管理员审批。七天未处理的邀请和申请自动失效。

适用于尚未在目标工作空间获得角色的用户。选择 1 到 2160 小时的临时授权或留空授予长期访问。临时授权不与其他组授权叠加。所有副本需保持时钟同步。到期后，管理请求及个人密钥认证均检查时间，无需等待配置重载。已经开始的请求不会被中断。管理员在 **Memberships** 移除临时记录时会一并删除相关数据库密钥。重新授权前先清理已到期的记录。

## 定期复核

组织或平台管理员在 **Organizations & access → Access reviews** 复核其他成员的工作空间权限。首次复核或距上次复核满 90 天的授权标记为 **Due**。到期提醒不会自动撤权。角色、模型列表、组织或工作空间的模型上限、授权有效期发生变化时，需要重新复核。

- **Keep** 保留当前授权，记录复核人和时间。
- **Revoke** 在同一事务内移除直接授权，阻断该工作空间当前的组继承，并删除关联的数据库密钥。文件管理的密钥需先从配置移除。
- **Restore inheritance** 允许重新继承。所有继承来源消失时阻断记录也会清除。旧密钥不会恢复，请重新签发。

## 个人预算和报表

先在各副本按[计量配置](../../examples/standalone-rbac/README.md#shared-metering-and-statements)设置独立 outbox、网关标识和价格版本。在所有副本的 `config.metering.budgets` 添加相同规则。以下示例为组织 a 的 alice 在 eng 中的所有个人密钥设置共享月度预算 10 万 tokens。

```yaml
- name: monthly
  subject: {organization: a, workspace: eng, user: alice}
  limit: {unit: Tokens, amount: 100000}
  reserve: 2048
  timeZone: Asia/Shanghai
  onBudgetExceeded: Block
```

使用登录 subject。省略 workspace 时，组织内所有工作空间共享这个人的额度。匹配的组织、工作空间和个人预算同时预留。每次请求需要有 2048 tokens 可用额度，否则返回 429。实际消耗可能超过预留量，超额会影响后续请求准入。平台管理员可在 **Usage & statements → Reconciliation** 选择 **User**，查看用量、供应商成本和分摊金额，在 **Budgets** 查看各用户的已用量、上限、预留和超额，在明细和 CSV 核对工作空间与用户。

Gateway API 使用[命名空间中的预算与角色绑定](../../examples/kubernetes-enterprise/README.md)。个人预算的 scope 设为 User，同一用户的不同 virtualKey 填写相同 user。首次升级到含 0003 的版本前必须排空旧写入、备份数据库和各独立队列，再一起升级，详见[迁移步骤](../../examples/standalone-rbac/OPERATIONS.md#personal-budgets-and-allocation)。上线前按[压测与生产验收清单](ACCEPTANCE.md)核对结果。
