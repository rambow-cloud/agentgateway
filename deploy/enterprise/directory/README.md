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
