# Standalone organizations and access

Use the [configuration](config.yaml) with a dedicated PostgreSQL database. The YAML file owns
the trusted issuer, platform administrators, listeners, authentication and the model catalog.
The database stores the directory and personal keys. Every replica sharing that database must use
the same issuer, administrators and security baseline. Each replica serves all organizations in
the directory. This example uses the Standalone gateway, including when deployed as a pod.

## Bootstrap

[Build the gateway with the UI](../../architecture/tenant-configuration.md#keeping-the-schema-and-ui-aligned).
Set `DATABASE_URL` to an empty PostgreSQL database and `OPENAI_API_KEY` to the provider credential.
Use a dummy provider key for a local test that only lists models. Start from the repository root.

```sh
ADMIN_UI_ENABLED=true ADMIN_ADDR=127.0.0.1:15000 \
  target/debug/agentgateway -f examples/standalone-rbac/config.yaml
```

The **admin listener grants full platform access without a login**. Keep it private and never
forward public traffic to it. With RBAC enabled, only loopback, a private Unix socket or
`ADMIN_ADDR=off` is accepted. Restrict local shell and pod port-forward access accordingly.

Open **Access → Users & roles** to reach [Organizations & access](http://127.0.0.1:15000/ui/access/directory) on the admin listener.

1. Under **Users**, add the immutable identity provider subject and a display name. The gateway
   stores a profile. Your identity provider manages credentials and login.
2. Under **Organizations**, add an organization. Select its administrators and eligible members.
   Set allowed models to `team/*`. Press Enter after each entry.
3. Choose **Add workspace** for this organization. Set the workspace limit to `team/fast`.
4. Under **Workspaces**, choose **Add member**, select the user, assign Developer and explicitly
   grant `team/fast` and `team/large`.
5. Under **Memberships**, choose **Issue key** and copy the one-time value to `CLIENT_KEY`.
   The workspace limit makes only `team/fast` visible to this key.

```sh
curl -fsS http://127.0.0.1:4000/v1/models -H "Authorization: Bearer $CLIENT_KEY"
```

Use `--validate-only` to check the YAML before starting the gateway. If you declare LLM keys
in the file, each key must have a valid organization, workspace and user in its `scope`.
Offline validation checks the scope format. Startup and reload also check that the membership
exists in the database.

## Authenticated management

Before adding users, replace the example issuer and administrator subjects in the file.
Attach the UI to a separate authenticated gateway. For browser login use the existing
[OIDC configuration](../traffic-unified-gateway/config.yaml). A sample addition to this file follows.
Set `OIDC_CLIENT_SECRET` to the IdP client secret. Generate a separate 32-byte session key once
with `openssl rand -hex 32`. Store its 64 hex digits in your secret manager and supply the same
`OIDC_COOKIE_SECRET` on every replica that handles browser login. Keep it stable across restarts.
Configure the redirect URI at the IdP, terminate TLS at the trusted reverse proxy and keep its
upstream port private. Forward the UI and API paths to port 4100.

```yaml
gateways:
  management:
    port: 4100
ui:
  gateways: management
  policies:
    oidc:
      issuer: https://id.example.com
      clientId: agentgateway-browser
      clientSecret: "${OIDC_CLIENT_SECRET}"
      redirectURI: https://gateway.example.com/oauth/callback
      scopes: [profile, email]
```

For bearer-token clients, use `ui.policies.jwtAuth` with the trusted issuer, audience and JWKS.
The access API accepts validated `iss` and `sub` claims. A forwarded username, display attribute or
model key cannot authenticate a management operation. Issuer and platform administrator changes
require a restart. A populated database is bound to its issuer. Plan a separate identity migration
before changing issuers.

| Management role | Scope and operations |
| --- | --- |
| Platform admin | Manage users, organizations, organization rosters, workspaces and memberships. Issue and revoke scoped keys. Access global resources and diagnostics. |
| Organization admin | Manage the organization's workspaces and role assignments for eligible users. Revoke keys within that organization. |
| Workspace admin | Manage other developers and viewers in the workspace by eligible subject. Revoke workspace keys. Only organization or platform admins may assign or change workspace admins. |
| Developer | Review personal memberships and issue or revoke personal keys. |
| Viewer | Review personal memberships. No management writes. |

A user can have different roles in multiple workspaces. An organization admin needs another
administrator to grant, change or remove their own workspace membership. Workspace limits may not be widened by an administrator who would
gain access to a previously excluded model. A platform admin retains full control.
Workspace admins can issue their own keys. Key issuance requires an active LLM router and a
writable replica. All personal keys use the member subject as owner. Moving a key to another
organization, workspace or user requires revocation and reissuance. Model authorization requires
an explicit membership and applies the intersection of organization, workspace, member and key limits.
An empty list denies model access. A change of management role alone does **not** revoke an existing
key. Clear the member's model grants to deny calls or revoke the key. Remove dependent keys before
removing a membership, then remove empty workspaces and organization assignments before deleting
organizations or users. These runtime limits cover the managed LLM router. Configure other
listeners and MCP separately.

## Persistence and concurrency

- `GET /api/config/access` returns the authenticated principal, the caller's visible directory,
  available actions, key metadata and current configuration generation. Neither key hashes nor
  plaintext appear in the list.
- `PUT /api/config/access?waitForReload=true` accepts a [typed change](../../ui/src/api/accessApi.ts)
  with `If-Match` set to that generation. For example,
  `{"action":"saveUser","value":{"id":"alice","name":"Alice"}}`.
  An absent or stale generation returns 412. A concurrent write during validation can return 409.
  Fetch a new snapshot before retrying.
- The browser sends `X-Agentgateway-Expected-Subject` with the URL-encoded JSON value of
  `principal.subject` on directory writes. This optional precondition returns 412 if the account
  has changed. The server authorizes requests using the authenticated principal. The directory
  page rechecks identity on focus and every ten seconds while active. It clears open drafts
  and one-time keys when it detects an account change.
- The server validates the complete candidate and commits the directory as a single versioned
  configuration resource. Unrelated configuration changes can also cause a conflict. Repeating an identical directory
  save leaves the generation unchanged.
  Each management request checks the database snapshot. Model calls use the last successfully
  loaded snapshot on that replica. Check `/api/runtime` on every replica after sensitive changes.
  A reload warning may accompany a committed change and its one-time secret.
- Use `UI_READ_ONLY=true` for replicas that should only consume changes. File writes are automatically
  disabled in RBAC mode. The [fixed tenancy policy](../llm-tenancy/README.md) remains available for
  deployments without RBAC. Do not combine it with this directory. For an existing installation,
  back up the configuration and database, provision a fresh directory, recreate assignments and
  rotate scoped keys before routing traffic to the new deployment.

## Repeatable check

Set `AGW_TEST_TENANT_DATABASE_URL` to an **empty, disposable** PostgreSQL database. Run with
Python 3 and the `cryptography` package. The test generates a temporary signing key, starts two
gateways, checks authorization and reloads, restarts the writer and leaves the database in place.
No real provider credential or external identity service is used.

```sh
python3 examples/standalone-rbac/verify.py
```
