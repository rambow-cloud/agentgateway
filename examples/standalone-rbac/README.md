# Standalone organizations and access

For image builds, a runnable OIDC lab and personnel lifecycle operations, see the [deployment guide in Chinese](../../deploy/enterprise/README.md).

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

## Personnel lifecycle API

Platform administrators can use the access endpoint with the same generation
precondition as other edits. Supply the immutable identity provider subject.
For example, the following change adds both profiles, organization assignments
and workspace bindings in one revision. The organization and workspace must
already exist. There is no implicit model grant or automatic key creation.

```json
{
  "action": "onboard",
  "organization": "north",
  "workspace": "engineering",
  "users": [{"id": "alice", "name": "Alice"}, {"id": "bob", "name": "Bob"}],
  "role": "developer",
  "allowedModels": ["team/fast"]
}
```

The batch accepts 1–100 distinct subjects. Existing names must match. Conflicts
or duplicate memberships reject the entire batch. Check Audit log by request ID
for all affected members. In the Users tab, paste two tab-separated columns
with no header. Search by subject or display name.

| Change to send | Effect across all organizations in this directory |
| --- | --- |
| `{"action":"suspendUser","id":"alice"}` | Deny management access and model grants. Keep existing keys and memberships. New key writes are blocked. |
| `{"action":"resumeUser","id":"alice"}` | Restore the retained access, including existing model grants and keys. |
| `{"action":"offboardUser","id":"alice"}` | Suspend, remove organization and workspace assignments and revoke all stored personal keys in one transaction. Resuming does not recreate those grants or keys. |

The profile remains suspended after offboarding. Revoke the IdP account and
sessions separately. Remove independently configured roles, credentials and
file-owned keys. A file-owned key that still references the subject prevents
the offboarding transaction. For urgent changes, suspend first and quarantine
any disconnected replica. Verify every serving replica has applied the
expected generation. File-defined platform administrators are protected.
Remove that grant and restart all replicas before offboarding them. Roll out
support for the suspended directory field to every replica before first use.
Older builds reject this field and may continue serving an earlier snapshot.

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

## Management audit

With `config.rbac`, the gateway records management changes and denied management requests in
`agw_audit`, independently of proxy logging. Platform administrators and the local admin listener
can query and export events. To give a reviewer read access across the issuer, add this under
`config.rbac` and restart all replicas. Use a group from the verified IdP `groups` array or a
`user` matching the verified subject. Grants from matching policies are combined.

```yaml
policies:
- name: inspect
  subjects: [{group: auditors}]
  grants: [{resource: audit, access: view}]
- name: export
  subjects: [{user: security-lead}]
  grants: [{resource: audit, access: view}, {resource: audit, access: export}]
```

**Access → Audit log** filters by time, actor, resource, organization and workspace. Expand a
row to see the correlation ID, identity source, key resource ID and membership change summary.
Export downloads a JSON page. These grants cover every organization in the issuer. Reserve
them for central reviewers. Export permits data retrieval even without the interactive view.
Ordinary members cannot modify or delete events using the management API.

- `GET /api/audit` and `GET /api/audit/export` accept exact `actor`, `resource`, `organization`
  and `workspace` filters and inclusive `from` and `to` times in Unix milliseconds. Pass the
  returned `next` as `before` to continue. A page defaults to 100 events.
- Each write starts with a durable pending record. An audit store failure at this step prevents
  the operation. Completion updates that record and stores additional batch items under the same
  `requestId`, returned as `X-Agentgateway-Audit-Id`. If completion fails, reconcile pending
  records against the applied configuration. Check the gateway logs and the
  `X-Agentgateway-Audit-Incomplete` header before retrying. A pending record can represent a
  committed write whose response was interrupted.
- `persistence` distinguishes a committed version from one confirmed applied by the local
  gateway. A failed or timed-out reload can leave a committed version in storage. Check each
  replica. An HTTP denial records an attempted operation. Failed authentication upstream of
  the management API belongs in the identity provider or ingress logs.
- Events use verified subjects, configured identifiers and a list of allowed change fields.
  Keys, headers, free-form names, model lists, prompts and request bodies are omitted. Keep
  secrets out of identifiers. Protect database credentials and restrict administrative SQL access.

## Standalone on Kubernetes

This uses the [Standalone chart](../../controller/install/helm/agentgateway-standalone).
It has the same YAML and PostgreSQL ownership as the local deployment. Keep Kubernetes Gateway
API resources under their controller and use a separate deployment for that mode.

1. Check the unmodified example with Helm and PyYAML using `examples/standalone-rbac/check-helm.sh`.
2. Create a Secret named `standalone-rbac` in the target namespace with `DATABASE_URL` and
   `OPENAI_API_KEY`. Use a dedicated database.
3. Build an image containing the UI and set `GATEWAY_IMAGE` to its full reference, including the
   registry and immutable tag or digest. Keep the [base values](values.yaml) unchanged.
4. Supply the real issuer and admin subjects in a separate `identity.yaml` as shown below.

```yaml
config:
  config:
    rbac:
      issuer: https://login.example.org
      admins: [admin-subject]
```

Verify that the final render preserves the baseline and uses exactly the requested image.
Run Helm with the target namespace selected.

```sh
export GATEWAY_IMAGE
examples/standalone-rbac/check-helm.sh identity.yaml
helm upgrade --install standalone-rbac controller/install/helm/agentgateway-standalone \
  -f examples/standalone-rbac/values.yaml -f identity.yaml \
  --set-string image="$GATEWAY_IMAGE"
```

Only the LLM port is served by the ClusterIP Service. Use a restricted port-forward for
bootstrap. Anyone able to forward the admin port can manage all tenants. For ongoing use,
configure the authenticated management listener above and keep the bootstrap listener private.
Use `UI_READ_ONLY=true` for a separate serving deployment if only one deployment should write.
Render and compare the baseline on each replica before a rolling update.

## Upgrade and restore drill

See the [operations guide](OPERATIONS.md) for the compatibility matrix,
backup and failover steps, measured recovery times and data loss.

Run the following as an unprivileged user with Python 3.11+ and PostgreSQL 17 `initdb`, `postgres` and `pg_ctl`
on PATH. Build the previous gateway from the pre-audit revision `d8fe4f8a` in a separate
checkout. The script starts its own disposable password-protected PostgreSQL instance. It
does not access the configured production database.

```sh
AGENTGATEWAY_PREVIOUS_BIN=/path/to/previous/agentgateway python3 examples/standalone-rbac/recovery.py
```

The drill upgrades from the previous gateway, rejects an invalid configuration drift,
stops the database during real proxy calls to a local model, checks replay and revocation,
rolls back the gateway, restores a cold backup and checks both views, versions, keys,
audit records and monthly statements for two organizations.
The prior binary requires a baseline without the new `policies` field. Keep writes frozen while
running that version because it cannot produce management audit events. The audit schema has
its own migration history so the prior binary can read the existing configuration store.

For a cold restore, drain writers, stop PostgreSQL cleanly and back up the entire cluster
including WAL, any external tablespaces, the matching YAML revision and secret references.
Restore into an isolated directory with the same PostgreSQL major version. Verify the issuer,
admin bindings, model discovery and revoked keys before admitting traffic. Reapply revocations
made after the backup. The drill explicitly checks that a later test write is excluded.

### Personal activity and traffic roles

Add grants under `config.rbac.policies`. The UI shows **Activity** under
**Personal keys** only for the verified owner who still has that workspace
membership. A viewer can inspect a key without permission to revoke it.
The two grants are independent.

```yaml
- name: personal
  subjects: [{group: developers}]
  grants:
  - {resource: logs, access: view, scope: {owner: self}}
  - {resource: llm.budget, access: view, scope: {owner: self}}
```

Enable `config.logging.database.enabled` for the most recent 50 request
summaries. The gateway stamps new rows with the active key ID and tenant
scope. Old rows without this marker remain unavailable here. The response
excludes prompts, completions, raw attributes and error text. Budget counters
are those currently visible to the serving instance. Revoking the key
removes personal access to both views. Use the platform APIs for investigations.

Traffic authorization uses separate top-level bindings, managed in the file
in hybrid mode. For example, merge the following with the existing configuration.

```yaml
config:
  standardAttributes:
    groups: jwt.groups
roleBindings:
- roles: [ai-user]
  subjects:
  - groups: finance
  - user: alice
    group: support
```

Use strict authentication. Only use verified identity fields in subject mappings.
A subject must match every listed attribute. Any matching subject grants all
listed roles. The default group uses API key group metadata or the first JWT
group. The custom groups attribute above matches any list element.
Use an allow rule such as `ent.has_role("ai-user")` for HTTP, or
`ent.has_role("ai-user") && mcp.tool.name == "echo"` for MCP. Missing roles
evaluate to false. A deny-only policy allows unmatched callers. Run
`agentgateway --validate-only -f config.yaml` before projecting the file.

### Fleet and production releases

Enable a fleet on a dedicated PostgreSQL database or isolated schema. All members must
use the same database, issuer and traffic file. Use a dedicated database role and set
its search path to the fleet schema if using one cluster. Stop other configuration
writers before adoption. A store claimed by a fleet refuses another fleet or issuer.
The PostgreSQL guard also prevents pre-existing Standalone writers from directly
updating production resources. Do not run older binaries against an active fleet.

Merge these fields into the Standalone example and name two real, distinct IdP subjects.

```yaml
config:
  fleet:
    name: production
  rbac:
    issuer: https://id.example.com
    admins: [release-engineer, reviewer]
```

Set `FLEET_GATEWAY_NAME` separately for each deployment. All replicas share that
name. The environment variables `FLEET_NAME` and `FLEET_GATEWAY_NAME` override the file.
On Kubernetes use one Deployment per gateway and a shared ConfigMap for the traffic
baseline. Expose the UI only on the management deployment through a private authenticated
listener named `management`. Set `UI_READ_ONLY=true` on traffic-only replicas. Configure
the management listener explicitly with `ui.gateways: management`. The controller in
Gateway API mode does not use this deployment model.

Go to **Fleet** to select a gateway, check its instances and review releases.
A proposal is a complete replacement of the entries in **Published resources**.
File resources, the existing shared database baseline, directory and personal keys
are separate. Direct production resource writes and cost catalog refresh are disabled.
Supported release kinds are traffic gateways, HTTP/TCP routes, LLM providers, models,
virtual models, MCP targets and LLM/MCP policies. Manage tenancy and key issuance
through Users & roles. Keep credentials out of proposals, whose history is visible
to platform administrators. Configure sensitive provider parameters via secret references.

```yaml
- kind: traffic.route
  scopes: [gateway:blue]
  value:
    name: canary
    gateways: public
    matches:
    - path: {exact: /canary}
    policies:
      directResponse: {status: 200, body: ready}
```

This example requires a file-owned `public` listener. Change the scope to
`fleet:production` to reach every gateway. Multi-gateway lists are supported
for models, virtual models, providers and MCP targets. Names must be unique
within each projected configuration. A changed projection on an online gateway
with a different file blocks publication. The digest covers canonical YAML before
environment expansion and excludes management settings. Verify environment values
and mounted secrets separately. Each replica reports independently every 10 seconds.
Offline begins after 90 seconds. Instances leave the status list after 24 hours.
A failed reload retains the last valid routing configuration. Check gateway logs for
the detailed diagnostic, which can contain sensitive data.

A different signed-in platform administrator reviews the diff and approves the
immutable proposal. Any change requires a fresh proposal. Publication compares both
the original file digest and database generation. A concurrent directory update also
invalidates pending approvals. An emergency rollback restores only the immediate
predecessor of the current release and requires a reason. Use the release UUID to
correlate the actor, reason and result in release history and the audit log.
The unauthenticated local bootstrap listener cannot approve or publish.

Use `GET /api/config/fleet` for status, proposals and active entries. Send POST to the
same endpoint with `If-Match` equal to the current generation. The allowed actions are
`propose` with entries and reason, `approve`, `discard` or `publish` with the proposal
id, and `rollback` with the active id and reason. Repeat the two-gateway test using the
same prerequisites as verify.py and an empty disposable PostgreSQL database.

```sh
python3 examples/standalone-rbac/verify.py --fleet
```

## Shared metering and statements

Add the following settings alongside the existing RBAC, hybrid storage and
PostgreSQL configuration. Give each replica its own private persistent volume
(mode 0700) and never reuse it across databases or issuers. Replicas sharing a
budget must use the same rules, issuer and price sources. Fleet supplies the
gateway name when enabled.

```yaml
config:
  metering:
    gateway: production
    outbox: /var/lib/agentgateway/usage
    priceVersion: contract-2026
    costCenters:
    - organization: a
      workspace: eng
      name: engineering
      allocationBps: 12500
      mcpUsers: [alice]
    budgets:
    - name: monthly
      subject: {organization: a, workspace: eng}
      limit: {unit: USD, amount: 500}
      reserve: 1
      onBudgetExceeded: Block
      timeZone: Asia/Shanghai
      thresholds: [50, 80, 100]
      timeoutSeconds: 300
```

LLM requests use the API key's persisted tenant. Enabling team budgets
requires scoped keys. MCP uses verified issuer and subject, with each subject
mapped to at most one workspace. Unmapped tool calls appear under Unassigned
traffic. Only dispatched calls count. Tool calls have no model token budget.

Omit workspace to share a monthly budget across the organization. Each logical
request reserves once in every matching budget under a PostgreSQL transaction.
Use whole tokens or USD with up to nine decimals. Admission checks used,
overflow and outstanding reservations. A Block rule rejects insufficient funds
with HTTP 429. Audit rules keep reporting above the limit. Both require a
healthy database at admission and fail closed when it is unavailable. A missing
price or usage consumes the corresponding Block reservation and is flagged
unknown. Empty usage and all-zero token counters are conservatively treated
as missing. Nonzero charges for pages or audio remain billable even without
token counters. Audit counts known amounts and records unknown attempts. Alerts are
unique per threshold and calendar month in Team budgets. Set the reservation
to the maximum plausible cost across retries and enforce model output limits.
Actual supplier spend can exceed the reserved amount. Excess remains visible
as overflow and reduces future admissions. A live request renews its lease.
An abandoned reservation expires. Late settlement still counts even when its
lease expired during a partition. Concurrent reservations during that partition
can exceed the provider spend target. Existing per-key limits apply separately.

Events include identifiers and numeric counters, without prompts, outputs,
tool arguments or credentials. The asynchronous local writer flushes on
graceful termination. A crash before fsync can lose queued events. The queue
admits up to 4096 in-flight or pending requests. Monitor free space, pending
.usage files and delivery errors. Recover by restarting against the same
volume and database. The event UUID and attempt number make retries idempotent.

Open **Costs → Usage & statements** as a platform administrator. The ledger
stores integer nano-USD and reports supplier costs, internal allocations and
software subscriptions separately. Each price label includes the SHA-256 of
the effective merged catalog at pricing time. A verified subject is required
to enter signed adjustments or close a past UTC month. Closure freezes a
snapshot. Late events retain their service month and post to the first open
month. Adjustments use UUIDs, a category, workspace, center, signed amount
and reason. CSV keeps numeric refunds and guards spreadsheet formulas.
Management reads and exports materialize a full organization-month in memory.
Size the management replica for the largest statement.

Install psycopg 3 alongside the test prerequisites above. Use an empty,
disposable PostgreSQL database. The test temporarily renames a ledger table
to exercise retries, and serves local OpenAI-compatible and MCP fixtures.

```sh
python3 examples/standalone-rbac/verify.py --usage
```

## Audit archive and SIEM

The optional PostgreSQL archive worker sends finalized, redacted audit records
over HTTPS. Configure exact organization IDs individually. An empty organization
selects only unscoped events (including many denied requests). Records still
awaiting their final status stay local for investigation. Organizations without
a destination are never sent or pruned.

```yaml
config:
  rbac:
    issuer: https://id.example.com
    admins: [platform-admin]
    policies:
    - name: records
      subjects: [{group: records-officers}]
      grants:
      - {resource: audit, access: view}
      - {resource: audit, access: delete}
  auditArchive:
    # caFile: /etc/trust/internal-ca.pem
    targets:
    - organization: a
      retentionDays: 90
      objects: https://storage.example.com/audit
      objectTokenFile: /run/secrets/storage
      siem: https://events.example.com/ingest
      siemTokenFile: /run/secrets/events
```

Use the same targets and retention on every replica. The first registration
pins the destination URLs and retention in the database. A conflicting replica
will fail startup. For a migration, hold deletion, drain workers and preserve
the complete chain under the new prefix before a DBA changes the pinned
settings. Rotate credentials by replacing the private token files. The
archive role needs conditional PUT and GET. Enforce object lock at the store
and withhold overwrite and delete privileges. Endpoints must accept bearer
authentication. A signed S3 endpoint needs a compatible HTTPS adapter.

Each JSON object contains up to 200 events and a manifest with a sequence,
event count, SHA-256 and previous object digest. The prefix is the hex SHA-256
of the UTF-8 issuer, a newline and the exact organization ID. A conditional PUT
uses If-None-Match *, then GET checks the bytes even for an existing object
(412). SIEM receives the same JSON via POST with its SHA-256 as Idempotency-Key.
Collectors must deduplicate on this key and return a success code after
durable acceptance. Errors trigger a retry with backoff up to 256 seconds.
Alert on the audit delivery failure log or nonzero failure count in Audit log.
A failed batch blocks subsequent deliveries for that organization.

Record the sequence and full digest from the chain head independently.
Download the corresponding prefix without reformatting, then run

```sh
python3 examples/standalone-rbac/verify_archive.py ./objects https://id.example.com a 12 "$CHECKPOINT_SHA256"
```

Audit grants are issuer-wide. A signed platform admin can place or release a
legal hold. Purging requires the explicit audit delete grant even for admins.
Limit this grant to trusted custodians. No automatic purge runs. Each confirmed
action deletes at most one expired local batch after SIEM acknowledgement
and byte-for-byte object verification. The server locks the organization,
checks the displayed hold revision and batch digest, and measures age from
the newest event against PostgreSQL time. A hold protects local evidence.
Set the corresponding external retention and legal holds at your storage and
SIEM providers. A database administrator with direct SQL access remains a
trusted operator. Back up the archive metadata together with the audit table.

Run the two-replica TLS exercise with openssl, psycopg 3 and a fresh test DB.

```sh
python3 examples/standalone-rbac/verify.py --archive
```
