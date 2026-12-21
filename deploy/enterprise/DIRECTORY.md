# LDAP、Active Directory 与多身份源登录

Standalone 信任一个 OIDC issuer。由身份代理显示身份源选择页并验证用户。这里使用 Dex 同时提供本地演示管理员与企业目录登录。网关按 issuer 和不可变的 sub 匹配人员，两个账号即使邮箱相同也不会合并。登录不会授予工作空间、模型或平台权限。

## 验证企业目录

在[本地 Compose 环境](README.md#本地环境)初始化后，从 `deploy/enterprise` 目录操作。仅连接隔离的测试目录。此示例浏览器回调使用回环 HTTP。

1. 准备可读取员工条目及必要属性的只读绑定账号、LDAPS 服务和签发其证书的 CA。服务端证书的 SAN 应包含 LDAP_HOST 中的主机名。Dex 容器必须能解析主机名并读取 CA 文件。
2. 将下列设置追加到权限为 0600 的本地 `.env`。从密码管理器注入 `LDAP_BIND_PASSWORD`。含特殊字符的值在 Compose 环境文件中使用单引号。不要提交凭据或输出完整的 Compose 配置。

```dotenv
LDAP_HOST=ldap.example.org:636
LDAP_CA=/secure/directory-ca.pem
LDAP_BIND_DN=cn=reader,dc=example,dc=org
LDAP_BASE_DN=ou=users,dc=example,dc=org
LDAP_LOGIN=uid
LDAP_SUBJECT=entryUUID
LDAP_FILTER=(objectClass=inetOrgPerson)
```

AD 可以改用以下设置。请根据实际域修改搜索范围。示例要求每个账户都具有唯一、不可变且永不复用的文本 employeeID。若域中无法保证这一点，先使用身份代理提供稳定标识。此配置还需要 cn 和 mail 属性。

```dotenv
LDAP_HOST=dc01.example.org:636
LDAP_BIND_DN=svc-gateway@example.org
LDAP_BASE_DN=DC=example,DC=org
LDAP_LOGIN=userPrincipalName
LDAP_SUBJECT=employeeID
LDAP_FILTER=(&(objectCategory=person)(objectClass=user)(!(userAccountControl:1.2.840.113556.1.4.803:=2)))
```

3. 启动两个身份源。Dex 的内存会话会随重建失效。

```bash
chmod 644 ldap.yaml
docker compose -f compose.yaml -f compose.ldap.yaml config --quiet
docker compose -f compose.yaml -f compose.ldap.yaml up -d --wait --wait-timeout 120
```

4. 打开 http://localhost:4100/ui/access/directory ，选择 **Sign in with SSO → Company directory**。登录后记录页面上的 subject。在独立的浏览器会话选择 **Email**，使用本地管理员创建该 subject 的用户并分配权限。回到员工页面刷新并核对权限。测试环境可通过密码管理器设置 `LDAP_TEST_USER` 和 `LDAP_TEST_PASSWORD` 后运行 `node smoke.cjs`，验证普通员工和管理员两条路径。测试会创建临时组织，要求前端的 Playwright 和 Chromium 已安装。
5. 恢复单身份源时执行 `docker compose -f compose.yaml up -d --wait --force-recreate dex gateway`。停用身份源后仍需在人员目录回收已有授权、密钥及会话。

## 生产部署

生产环境使用[外部身份和数据库](README.md#外部身份和数据库)。在受管 Dex 中将 [ldap.yaml](ldap.yaml) 的连接器加入 connectors，注入同名环境变量和 CA，配置 HTTPS 入口、持久化存储、会话有效期及受控的机密客户端。关闭演示密码库。已有上游 OIDC 也可以通过 [Dex OIDC 连接器](https://dexidp.io/docs/connectors/oidc/) 接入同一选择页。每个连接器必须使用唯一且稳定的 id。更改连接器 id、issuer 或 LDAP_SUBJECT 前需迁移人员绑定并保留应急管理通道。

Standalone Helm 的所有副本使用同一 issuer、回调和会话密钥。Gateway API 模式下 Kubernetes API Server 独立验证令牌，沿用集群的 OIDC 组映射及命名空间授权。不得将本示例的演示管理员或网关会话配置为集群管理凭据。
