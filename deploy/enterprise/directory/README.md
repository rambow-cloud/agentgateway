# 共享目录的 PostgreSQL 迁移

这是可选的项目扩展。它沿用 [Standalone 存储](https://docs.solo.io/agentgateway/standalone/latest/reference/configuration/)中的 PostgreSQL 和现有管理 API，不增加原版配置项或 CRD。迁移本身不会向集群提供数据库连接或授予跨组织访问权限。两种模式的查询接入见 #89。

## 升级

在 PostgreSQL 17 的既有混合存储中执行。每个数据库或独立 schema 只对应一个目录和 issuer。先备份数据库，在恢复出来的副本验证，再于低流量窗口执行。以下命令从本目录运行，使用已有的 PG 环境变量或连接服务，使用与应用写入配置相同的非超级用户和可信 search_path，并确认 current_schema() 是目标库的 schema。脚本会将查找路径固定到该 schema。该角色须拥有 agw_config_resources 及在目标 schema 建表和创建函数的权限。

```sh
psql -X -v ON_ERROR_STOP=1 -c 'SELECT current_database(), current_schema(), current_user'
psql -X -v ON_ERROR_STOP=1 -f check.sql
```

若返回冲突或孤立关系，先在旧目录核对成员资格、调整重名，再重新检查。报告只读，包含人员标识，请限制访问。部署脚本会在一个事务内锁定配置写入、校验外键和唯一约束、建立触发器并同步当前数据。数据库约束仍会拒绝检查后并发写入的冲突。未建立目录时，第一次写入会填充这些表。

```sh
psql -X -v ON_ERROR_STOP=1 -f up.sql
psql -X -v ON_ERROR_STOP=1 <<'SQL'
SELECT issuer, revision,
    (SELECT count(*) FROM agw_directory_organizations) AS organizations,
    (SELECT count(*) FROM agw_directory_workspaces) AS workspaces,
    (SELECT count(*) FROM agw_directory_users) AS people,
    (SELECT count(*) FROM agw_directory_members) AS members,
    (SELECT count(*) FROM agw_directory_bindings) AS direct_grants
FROM agw_directory_current;
SQL
```

用户以 issuer 和原用户 ID 识别，空间 ID 限定到所属组织。组织成员与管理员可以是同一人。同一组织内空间名称必须唯一，不同组织可以重名。不要直接写关系表。原 `rbac.directory/default` 记录是唯一写入来源，每次变更都会在同一事务内重建当前关系表，开销随目录规模增长。原解析器继续处理组继承、排除项、暂停、到期及模型限制。直接绑定表不能单独用于授权。

历史表按源 UID 和 revision 保存完整目录快照，含人员资料和组关系。仅从迁移时数据库尚存的版本开始，不追溯已被覆盖的数据。不要将历史表或配置表授权给前端账号。按组织数据保留要求限制历史访问和备份。

## 回滚和复测

```sh
psql -X -v ON_ERROR_STOP=1 -f down.sql
psql -X -v ON_ERROR_STOP=1 -c "SELECT uid, revision, deleted_at FROM agw_config_resources WHERE kind='rbac.directory' AND id='default'"
```

回滚会移除同步触发器、函数和当前关系表，保留源记录、IdP 资料及历史表。再次执行 up.sql 会按最新源记录恢复。停用期间的中间版本不会补录。用 `./test.sh` 在无外部网络的临时 PostgreSQL 17 容器中重放旧结构、失败回滚、更新和删除，不使用当前连接。

## 让两种部署读取同一目录

Standalone 使用配置了 `config.rbac.issuer` 的混合存储，应用上面的 up.sql。K8s UI 后端使用同一个 OIDC issuer 和数据库 schema。只把查询权限给可信的后端服务账号，不能将账号或函数直接提供给用户。函数以所有者权限查询，调用方负责验证 OIDC 身份。使用非超级用户作为所有者，禁止不受信任的角色在该 schema 创建对象。示例假设已创建独立登录角色 directory_reader 并将其 search_path 限定到目标 schema。将 public 替换为实际 schema。

```sql
GRANT USAGE ON SCHEMA public TO directory_reader;
GRANT EXECUTE ON FUNCTION public.agw_directory_session_page TO directory_reader;
```

用 Secret 管理器提供包含 PostgreSQL URL 的 `directory-reader` Secret，生产连接应验证服务器证书及主机名。不要复用拥有写权限的网关数据库凭据。按[官方 UI 后端扩展环境变量](https://docs.solo.io/agentgateway/kubernetes/latest/reference/helm/agentgateway/)的格式合入已有 Helm values。AGW_DIRECTORY_URL 为本项目可选目录扩展的环境变量。

```yaml
ui:
  backend:
    extraEnvs:
      AGW_DIRECTORY_URL:
        valueFrom:
          secretKeyRef:
            name: directory-reader
            key: url
```

用已登录浏览器调用 `GET /api/config/access/directory?kind=members&organization=a&limit=25&offset=0`。kind 可选 organizations、workspaces、members。organization 和 id 按原始 ID 精确筛选，q 在 ID 和名称中匹配字面子串。分页从零开始，每页默认 25，最多 100。响应的 items 和 total 都按当前可见范围计算。未启用返回 404，数据库不可用返回 503。未验证、暂停、身份来源不同或未登记的用户不能查询目录。

组织管理员可查看本组织所有成员及空间。其他成员只能查看自己的成员记录和仍有直接或组授权的空间。平台管理角色本身不授予跨组织目录访问权。当前版本只接受同一 issuer 下与原目录 ID 一致的 sub，不自动匹配邮箱、用户名或同名外部账号。

在一次性测试库用 Standalone 初始化混合存储，加载 `fixture.sql` 并运行 `up.sql`。从仓库根目录设置 AGW_TEST_DIRECTORY_URL 指向这个测试库后运行：

```sh
cargo test --locked -p agentgateway --lib -- scoped_directory_page
go test ./controller/pkg/enterprise -run TestScopedDirectory
```

## 历史账号与 IdP 资料核对

这是项目扩展。身份键是受信任的 `issuer` 和不可变的 `subject`，后者必须等于现有用户 ID。不同发行方使用独立配置库或 schema。登录名、邮箱和目录显示名均不能决定身份。仅用于已经存在的账号。如果旧系统只保存了邮箱，先在 IdP 核对原始 subject，不允许根据同名资料自动合并。此流程不迁移 ID，不会赋予新账号历史成员资格。

执行上面的升级后，由受信的独立资料管理员从 IdP 获取稳定标识。这里的 externalId 是该发行方范围内唯一且不可重新分配的人员标识，与组织级 SCIM externalId 的作用域不同。只授予资料管理员 `GRANT EXECUTE ON FUNCTION agw_directory_profile(text,jsonb,jsonb) TO profile_operator`，不要将该权限授给 UI 或只读目录账号。要求数据库 schema 仅受信任的迁移账号可写。

在独立的 `psql -X -v ON_ERROR_STOP=1` 会话中预览。以下为测试样例，实际运行应使用受保护的参数传入，避免把个人资料写入历史命令和日志。

```sql
\set profile '{"issuer":"https://idp.example","subject":"u","externalId":"123","userName":"alice","email":"a@example.com"}'
SELECT agw_directory_profile(current_schema(), :'profile'::jsonb) AS preview \gset
SELECT jsonb_pretty(:'preview'::jsonb);
```

对照目录实例、版本、停用标志、原资料和新资料。邮箱可选，省略会清除已有邮箱。重建目录后，若显示 `rebindFrom`，需另外核实旧目录实例和该身份的连续性。旧确认失效，原 externalId 不可更换，旧邮箱不会自动沿用。保持自动提交，人工核对无误后在同一会话单独确认。

```sql
SELECT agw_directory_profile(current_schema(), :'profile'::jsonb, :'preview'::jsonb);
\unset preview
\unset profile
```

- 预览不写入资料。确认会重新核对输入和目录版本，任一变化必须重新预览。一次只更新一个用户。外部标识不符时中止并人工排查，不通过重命名或解除停用来解决冲突。
- 资料表记录最后确认的数据库会话用户、时间、版本和关联的源目录版本。更新资料不会修改配置源、登录、角色、账本或密钥归属。它也不会将目录显示名改成 IdP 登录名。
- 回滚时撤下函数，保留资料和历史供审计。按个人信息保留策略限制表及备份的访问。新目录不会按旧目录的资料重新授予访问权。

## 在 K8s 的 Users & roles 页面管理共享目录

这是项目自选扩展。需要部署一个使用 PostgreSQL 的目录写入端。K8s 的 UI 服务将本人令牌转给同一个受保护的管理入口，沿用其授权、目录校验、审计和并发控制。K8s UI 不持有数据库写入凭据。管理平台的 global.Admin 与目录的 platform admin 分别配置。

1. 按 [Standalone 人员目录](../../../examples/standalone-rbac/README.md)配置文件、混合存储、不可变的 `config.rbac.issuer` 和 `config.rbac.admins`。这是项目员工目录，与官方顶层管理权限 `rbac` 分开。按上文完成当前目录的 PostgreSQL 迁移。保护文件、数据库及备份。
2. 将入口通过 TLS 暴露到受信内网，例如 `https://directory.example.com`。必须指向已启用 `ui.policies.jwtAuth` 的管理网关，禁止指向不鉴权的私有 admin listener。校验证书、主机名、签发方、受众、过期时间和签名。允许 UI Pod 访问，限制其他来源。先确认直接请求 `/api/config/access` 匿名失败，凭本人令牌返回的 `principal.subject` 与 JWT 的 sub 一致。代理不得改写此令牌。
3. 配置 [K8s 外部 OIDC](../KUBERNETES.md)，使用同一签发方。浏览器访问令牌须同时满足 K8s 管理端和目录网关的受众要求。只允许可信管理员更改转发目标、证书和 DNS。合并以下 values，移除上文只读分页使用的 `AGW_DIRECTORY_URL`。两种接入方式互斥。

```yaml
ui:
  backend:
    extraEnvs:
      AGW_DIRECTORY_ORIGIN:
        value: https://directory.example.com
```

4. 访问 `/ui/access/directory`。通过组织行中的 Add workspace 创建空间，在 Workspaces 编辑名称，再从另一个部署核对同一 ID 和版本。若返回 412，刷新后核对最新资料并重新编辑。写入超时可能已经提交，先检查版本和审计，再决定是否重试。单次写入限 1 MiB，响应限 8 MiB。个人密钥和用量仍属于这个共享目录的网关，K8s 原生 Virtual Keys 单独按集群权限管理。
5. 启用后，单副本 UI 在有界会话缓存中保留已验证的访问令牌，仅在有效期内使用。只向固定服务转发目录接口、分页和密钥活动请求，不转发 UI Cookie。移除环境变量并重启 UI 即可断开写入端，不会删除用户或授权。使用专门的信任库和短时令牌，禁止记录请求头及响应正文。

在仓库根目录执行跨模式测试。需要带 UI 的网关二进制、前端构建产物、Playwright Chromium 和独立的**空测试库**。测试创建临时签发方和 TLS 入口，在本地运行 K8s UI 后端和真实网关，不访问生产 Kubernetes。库中写入测试组织和空间，重复运行需换空库。不要使用生产数据。

```sh
export AGW_UI_DIST="$PWD/ui/dist" AGENTGATEWAY_BIN="$PWD/target/debug/agentgateway"
export AGW_TEST_BROWSER=1 AGW_SCREENSHOTS="$(mktemp -d)"
export AGW_TEST_DIRECTORY_WRITE_URL="${TEST_DATABASE_URL:?use an empty disposable PostgreSQL database}"
go test -count=1 ./controller/pkg/enterprise -run '^Test(DirectoryGateway|SharedDirectoryBrowser)$'
```

## 归档组织或工作空间

在 Users & roles 的 Organizations 创建组织，再从组织所在行选择 Add workspace。用 Edit 改名，ID 和父组织不可在表单中修改。活动组织名必须唯一，空间名称仅在所属组织内唯一。已有同名记录先在原目录中核对和改名。

1. 归档前备份数据库并确认已保留历史账单。工作空间应先撤销依赖的密钥和成员、清除组授权、处理活动申请。空间由所属组织管理员或平台管理员归档。另一个组织里的同名空间不受影响。
2. 组织归档由平台管理员执行。先归档其中的工作空间，清除组、成员、SCIM 关联与活动申请。归档后原组织的管理权限一并退出活动目录。单击 Archive 并确认。若被拒绝，按提示清理依赖后再试。
3. 在 Archived 查看名称、原组织及工作空间 ID、归档时间。平台管理员能查看所有记录。组织管理员只能查看其当前组织中已归档的空间。该操作保留原 ID，不能撤销或复用该范围的 ID，不删除历史账本。原有 removeOrganization 和 removeWorkspace 请求也遵守归档限制。
4. 归档记录随目录文档保存，仅预留从本版本开始归档的 ID。升级前已删除对象的 ID 不会自动从历史记录补录，请避免重复使用。先升级所有读写同一数据库的组件，再开始归档。旧版会拒绝包含 archived 字段的目录文档。若需回滚，请停写后核对备份时间以来的目录、密钥和账本变化，不要直接启用旧版写入或删除归档记录。

### 停用和重新启用

停用按目录的 issuer 和用户 sub 生效，覆盖该身份在所有组织的目录访问与受管模型使用。同名但 sub 不同的人员互不影响。已有的数据库密钥和文件密钥保留，重新启用只按当前成员关系重新求权。要永久撤销，先移除文件密钥，再撤销数据库密钥或完成离职流程。外部 IdP、独立 Kubernetes 授权、第三方令牌和 Secret 需分别处置。

重新启用后，目录只接受签发时间 iat 晚于恢复时刻的已验证 JWT。时间按 Unix 整秒计算，恢复同一秒签发的令牌也会被拒绝。请同步 IdP、数据库和网关的时钟，并确认 ID Token 和访问令牌均含整数 iat。旧令牌或缺失 iat 的受影响会话返回 403，用户需重新登录获取新令牌。删除并重新创建相同 sub 也会保留撤销记录。Standalone 浏览器以加密会话中的首次登录签发时间为准，静默续期不会延长该时间。无首次登录时间的旧会话在恢复后需要退出再登录。Bearer 请求以当前令牌的签发时间为准，网关无法撤销 IdP 的刷新令牌。

升级前暂停目录写入并备份。先对已启用 SQL 分页的库重跑 up.sql，按上文授予读取角色新函数权限，再升级全部管理服务和网关，最后恢复写入。旧分页函数无法传递签发时间，对恢复过的用户拒绝读取。旧二进制无法读取已保存 revokedThrough 的目录，回退前需恢复相容的备份并在 IdP 处使旧会话失效。

### IdP 分页对账

对账属于可选目录扩展。IdP 连接器使用已分配给组织的 SCIM 服务身份，直接访问网关的 JWT 管理监听器。连接器自行保管凭据，按不可变的 userName（OIDC sub）提交人员快照。浏览器无需接触 IdP 令牌。首次写入前升级所有实例，旧版本不能读取保存了 sync 的目录。

1. 从身份源获取稳定快照和可信总人数。用服务身份 GET /api/config/access，记录 generation。响应中的 sync 仅向此服务显示所属组织的批次进度。
2. 使用相同 Bearer 身份 PUT /api/config/access?waitForReload=true，设置 Content-Type 为 application/json、X-Requested-With 为 agentgateway、If-Match 为刚读取的 generation。下面是一批两人的第一页。

```json
{
  "action": "stageSync",
  "value": {
    "organization":"north", "batch":101, "full":true,
    "offset":0, "total":2, "complete":false,
    "users":[{"userName":"u10", "displayName":"Jordan Lee", "active":true}]
  }
}
```

3. 按响应的新 generation 继续提交。第二页使用 offset 1，只有来源确认成功结束且累计人数与 total 相符时才发送 complete 为 true。超时、权限不足、部分返回或快照失效时停止提交，禁止用已读数量改写 total。重试先 GET 当前进度，从 received 续传。相同页可以重发，版本冲突返回 412。人数、快照或模式改变时从 offset 0 开始新批次，batch 为递增正整数。每页 1 至 200 人，单批最多 10000 人。拒绝空扫描。
4. 平台管理员在 Organizations & access → IdP sync 查看来源、计划变更和冲突。解决冲突后点击 Retry preview，核对撤销范围再确认 Apply batch。批次按版本整体生效。操作期间直接 SCIM 用户写入会令未完成的批次失效，需重新扫描。清除或变更组织的 SCIM 服务身份会清除其批次进度。
5. full 为 true 时，仅对该组织受管且本次缺失的人员停用组织成员关系。full 为 false 时，仅处理显式提交的状态。普通本地身份不会被接管。该接口不修改邮件、外部标识、组或授权定义。人员停用会移除该组织中的组成员关系和工作空间授权，并撤销关联的数据库密钥。外部 IdP 会话和集群凭据应单独处理。数据库历史包含已提交的人员信息，需要按目录数据控制访问和备份。

同步服务身份必须与平台管理员分离。网关在暂存和应用前校验管理员目录响应大小，超过 7 MiB 时拒绝写入，给 K8s 代理的 8 MiB 上限预留空间。请改用较小的增量批次或精简目录。审计中按 directorySync、组织和请求 ID 关联批次、人员标识、动作及撤销的受管密钥数量。

## 可选的集群资源归属

此扩展与[官方自定义维度](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/customize/)独立。先执行上面的目录升级，再用同一数据库所有者执行以下命令。单独执行 `up.sql` 不会安装归属接口。

```sh
psql -X -v ON_ERROR_STOP=1 -f mappings.sql
```

只有受信任的集群适配器可以维护 `agw_directory_resources`。每个集群使用稳定且唯一的标识。按实际监听结果登记完整 apiVersion、kind、namespace、name 和 UID，集群级资源的 namespace 为空字符串。dimensions 仅列出已声明且允许用于计量的维度。observed_until 是观测租约的截止时间。仅续租时保持 registration 不变，退出监听、资源删除或租约中断后重新登记时生成新的 registration。不要向终端用户开放清单表的写权限。

仅向受信任的跨组织管理服务授予函数调用权限。函数可以操作整个目录，调用服务负责验证管理员身份和集群权限。下例为已登记的两个 UID 预览并提交关联。不要把数据库口令放在命令行中。

```sql
SELECT agw_directory_map(current_schema(), 'a', 'one', 'east',
    ARRAY['uid-red','uid-blue'], 'costCenter', NULL, NULL) AS preview \gset
\echo :preview
-- 确认资源、目录版本和变更清单后再单独执行。
SELECT agw_directory_map(current_schema(), 'a', 'one', 'east',
    ARRAY['uid-red','uid-blue'], 'costCenter', NULL, NULL, :'preview'::jsonb);
```

每批最多 100 个 UID。最后两个可选业务参数分别为组织中的有效用户 ID 和失效时间（Unix 秒）。归属只用于计量，不授予资源访问权限。跨组织或跨工作空间改派前，原管理方必须先释放映射，包括已过期映射。释放时将维度、用户和截止时间同时置为 SQL NULL，同样需要预览和确认。归档后可以按原目录 UID、组织和工作空间释放已有映射，无法再为该空间新增映射。遇到 SQLSTATE 40001 时重新读取清单并预览。历史仅追加，`down.sql` 删除接口并保留归属记录和观测清单。回滚时同时停止清单同步和所有归属读取。重新启用前清空过期清单并重新核对资源与绑定。

执行 `bash test.sh` 可在隔离的 PostgreSQL 17 中验证多集群同名、批量关联、冲突、重放、停用、释放和回滚。

清单同步和请求查询使用独立的数据库角色，仅授予目标 schema 的 USAGE 及下列函数的 EXECUTE。按集群信任域隔离数据库角色和 schema，函数参数中的集群名用于定位数据，不构成访问控制。

```sql
GRANT EXECUTE ON FUNCTION agw_directory_scan, agw_directory_observe TO inventory_writer;
GRANT EXECUTE ON FUNCTION agw_directory_resolve TO usage_reader;
```

同步方先调用 `agw_directory_scan(current_schema(), 'east')` 取得一次性 UUID，然后读取完整监听范围。使用单独的短事务提交 `agw_directory_observe(current_schema(), 'east', ticket, inventory, declared)`。inventory 为包含 uid、api_version、kind、namespace 和 name 的 JSON 数组，declared 为声明维度 ID 的 text 数组。只在确认清单为空时提交空数组。读取失败或分页中断时禁止提交。更新的扫描会使旧凭据失效，租约从扫描开始计算 60 秒。删除维度会保守地重置该清单中携带此维度的登记，相关归属需要重新确认。

请求开始时调用 `agw_directory_resolve(current_schema(), 'east', 'uid-red', 'gateway.networking.k8s.io/v1', 'HTTPRoute', 'red', 'chat')`。成功返回归属及映射版本，未命中或查询不可用时按未解析处理，不回退到名称或上一个版本。历史请求保留当次结果。同步前发生的集群变动有传播延迟，清单不能作为授权依据。

在 K8s UI 后端以 Secret 注入单独的 `AGW_MAPPING_URL`（inventory_writer 连接串）。要求已启用 OIDC、成本管理，目录读取或写入服务指向同一目录，`LOCAL_CLUSTER_NAME` 为唯一的稳定集群名。所有 UI 副本必须使用相同监听范围。首次运行和每 20 秒按 WATCH_NAMESPACES 读取 HTTPRoute 及控制平面维度 ConfigMap，仅登记未处于删除过程的 HTTPRoute。沿用原有 RBAC，无须添加集群写权限。一次扫描最长 15 秒，读取不全会放弃续租。范围切换时先停止旧副本，等租约到期后再启动新副本。撤除扩展时同时移除代理的查询配置。

在启用 xDS PostgreSQL 计量的代理中，通过 Secret 注入 `AGW_DIRECTORY_LOOKUP_URL`（usage_reader 连接串），将 `AGW_DIRECTORY_CLUSTER` 设置为 UI 后端使用的 LOCAL_CLUSTER_NAME。两项同时留空时保持原有归属规则。启用时每次 AI 请求在原生预算准入后，按控制器通过内部 xDS 提供的最终 HTTPRoute UID 和完整名称查询一次。没有 UID、身份不匹配、超时（250 ms）或查不到归属时记为未分配。指定用户代表费用归属，不改变请求主体、标准维度和授权。MCP 不使用此查询。

运行库的 `agw_usage_attributions` 用 event_id 关联 `agw_usage_events.id`。snapshot 保存本次查到的集群、UID 和归属（含维度与版本），assignment 为空表示未解析。按费用明细保护与保留快照。先升级控制器与计量代理，再开启归属查询，避免新旧代理混跑导致统计口径不一致。回滚到不支持归属的代理前停止入口流量，确认所有副本的 outbox 已完全投递，备份账本。代理不得使用目录所有者或清单写入凭据。

### 目录中的资源映射

重新执行 `mappings.sql`，授予受信任的 UI 后端以下权限。跨组织操作权限仅限服务端。前端用户不得直接连接数据库。

```sql
GRANT EXECUTE ON FUNCTION agw_directory_mapping_page, agw_directory_map TO inventory_writer;
```

可使用 `AGW_DIRECTORY_URL` 读取目录，也可改用 `AGW_DIRECTORY_ORIGIN` 连接同一目录的 Standalone 写入服务，两者不能同时设置。AGW_MAPPING_URL 必须指向该目录。只显示当前主体担任组织管理员的工作空间，仍需全局读权限和对应的 HTTPRoute 查看权限。仅 global.Admin 在开启 costManagementWrites 时可以预览及确认。再次检查权限、UID、活动成员、维度和预览版本后整批提交。其他组织的归属仅显示冲突，不显示目录信息。只读或关闭扩展时不允许提交。已移出权限范围或已归档的归属由受信任的数据库管理服务按上文流程释放。
