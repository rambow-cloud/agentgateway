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

回滚会移除同步触发器、函数和当前关系表，保留源记录及历史表。再次执行 up.sql 会按最新源记录恢复。停用期间的中间版本不会补录。用 `./test.sh` 在无外部网络的临时 PostgreSQL 17 容器中重放旧结构、失败回滚、更新和删除，不使用当前连接。

## 让两种部署读取同一目录

Standalone 使用配置了 `config.rbac.issuer` 的混合存储，应用上面的 up.sql。K8s UI 后端使用同一个 OIDC issuer 和数据库 schema。只把查询权限给可信的后端服务账号，不能将账号或函数直接提供给用户。函数以所有者权限查询，调用方负责验证 OIDC 身份。使用非超级用户作为所有者，禁止不受信任的角色在该 schema 创建对象。示例假设已创建独立登录角色 directory_reader 并将其 search_path 限定到目标 schema。将 public 替换为实际 schema。

```sql
GRANT USAGE ON SCHEMA public TO directory_reader;
GRANT EXECUTE ON FUNCTION public.agw_directory_page TO directory_reader;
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
