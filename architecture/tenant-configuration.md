# Tenant configuration in the admin UI

For database-managed organizations, users, workspaces and delegated administration, see the
[Standalone RBAC guide](../examples/standalone-rbac/README.md). In that mode the directory API
projects membership into the LLM policy automatically. The policy editing steps below describe
deployments without `config.rbac`.

The [scoped LLM key example](../examples/llm-tenancy/README.md) exercises the local LLM router.
Keep the admin UI and configuration API restricted to trusted operators.
A key's membership limits model discovery and invocation on this router.
It grants no management rights. The operator's model catalog can include models denied to the key.

## Keeping the schema and UI aligned

The [Rust configuration types](../crates/agentgateway/src/types/local.rs) define the configuration format.
The [membership resolver](../crates/agentgateway/src/http/apikey/tenancy.rs) enforces cross-field rules when loading it.
After changing these types, regenerate the checked-in schema and build the UI from the same revision.

```sh
cargo xtask schema
(cd ui && pnpm lint && pnpm build)
cargo build --locked -p agentgateway-app --features ui,schema
```

The UI's [schema generator](../ui/scripts/generate-schema.mjs) reads `schema/config.json` and writes
`src/gateway-config.d.ts` and `src/generated/schema.json` under `ui/`.
Running `pnpm generate-schema` in `ui/` refreshes them directly. Lint also runs the generator.
The policy registry, key form and Playground have their own behavior and require tests when the contract changes.
Rebuild the binary to ship new embedded UI assets. Editing a local membership uses the runtime reload path below.

## From an operator edit to a gateway request

1. The UI reads `GET /api/config/resources/{kind}`. Each row identifies its source.
   **LLM Policies → Tenant model access** edits the entire membership tree as YAML.
   It saves `llm.policies.tenancy` via `PUT /api/config/resources/llm.policy/tenancy` with a `value` field.
2. **API Keys → New scoped LLM key** takes a membership from that tree.
   Creation uses `PUT /api/config/resources/llm.apiKey` with a `resources` array and `If-None-Match: *`.
   Each entry's `value.scope` identifies one organization, workspace and user.
   The corresponding file location is `llm.policies.apiKey.keys[]`. Global keys use `identity.apiKey` and cannot authenticate on this router.
3. The [admin handlers](../crates/agentgateway/src/ui.rs) validate the proposed configuration before storing it.
   Tenancy requires strict local API key authentication and a valid membership for every local key.
   During migration, update the tree and existing local keys together if intermediate edits would violate these rules.
4. The [state manager](../crates/agentgateway/src/state_manager.rs) watches for changes, reloads configuration and updates local routing state.
   Each key receives the intersection of organization, workspace, user and optional key grants.
   The gateway authenticates requests and applies that filter even when a browser has stale data.
5. The [UI hooks](../ui/src/hooks.ts) invalidate the current client's resource, config, raw YAML, config dump and runtime queries after a successful mutation.
   Active queries fetch fresh data. Generated secrets are shown once. A hash alone cannot populate a Playground credential.

## Storage and concurrent edits

| Storage mode | Write destination and reload | Concurrency considerations |
| --- | --- | --- |
| `file` | The server validates the full configuration, writes the file and relies on the file watcher. | File items lack per-row revision checks. Coordinate writers to avoid overwriting another edit. |
| `hybrid` | The server validates the file baseline merged with database resources. The UI treats file-owned resources as read-only by default. | Database row updates and deletes send the loaded revision in `If-Match` when available. A stale write returns HTTP 412. Reopen the editor and reapply the edit. |
| `readOnly` | The admin API rejects configuration writes with HTTP 403. | Update the configuration through its external owner. |

In hybrid mode, inspect resource rows and their sources. The raw file endpoints `/api/config` and
`/api/config/raw` omit the database overlay. The [config store](../crates/agentgateway/src/config_store.rs)
uses in-process change notifications for SQLite. PostgreSQL uses LISTEN and pg_notify and reloads after reconnecting.
A database generation check protects validation against competing database commits.

## What a successful save tells the operator

[UI writes](../ui/src/api/configApi.ts) request `?waitForReload=true`.
The gateway waits up to 30 seconds for a local reload after persistence.
This does not confirm an exact revision under concurrent writes or propagation to every replica.

- An HTTP 500 or 504 with both `error` and `response` means the write persisted but reload failed or timed out.
  The UI warns and preserves the response, which can contain a one-time key. Check the saved resource before retrying.
- Check `GET /api/runtime` for `configReload.synchronized` and `configReload.lastError`.
  A failed change can leave earlier permissions active. Verify a revocation on each serving replica with the affected key.
  Use `GET /v1/models` and an actual model request to distinguish catalog visibility from enforcement.
- A second tab has its own cache. The [five-second stale time](../ui/src/main.tsx) is not a polling interval.
  Window focus refetching is disabled. Refresh the other tab and reopen a pinned editor before making another change.

For multi-operator deployments, consider exposing saved and applied revisions per replica and notifying clients
when a resource revision changes. Refresh lists while preserving unsaved edits and warning about conflicts.
Keep server-side management authorization separate from the LLM key scope.

## Kubernetes ownership

Choose one writer per resource. The [PostgreSQL example](../examples/llm-tenancy/postgres/README.md)
uses the existing standalone chart with `mode: database`. Its ConfigMap supplies a read-only
baseline to the local loader. A Helm or GitOps controller can reconcile that deployment.

| Deployment | Desired state | Operational trade-off |
| --- | --- | --- |
| Standalone gateway on Kubernetes | Git or an operator owns the ConfigMap, Secret references, listener, strict authentication, membership tree and model definitions. The admin API owns scoped keys in PostgreSQL. | Key rotation and revocation need no manifest edit. Membership changes go through rollout review. |
| Standalone with frequently changing memberships | Omit the entire `tenancy` policy from the baseline and let a trusted admin provision `llm.policy/tenancy` in PostgreSQL. Keep the listener off traffic until the policy is present and verified. | The UI can update the tree without a rollout. The tree has one revision, so concurrent edits can conflict. Without that policy ordinary global key rules apply. |
| Gateway API controller | Kubernetes Gateway, route, backend and policy resources drive the [controller](../controller/pkg/syncer/) and xDS. Keep those resources out of the local overlay. | Native reconciliation and Kubernetes RBAC govern routing. The local tenancy policy does not attach to xDS routes. |

When Gateway API is required today, route through it to a separate standalone tenant gateway
Service. Keep provider credentials and membership enforcement on that gateway. Restrict direct
provider paths and preserve the client credential across the hop. This adds a network hop but
avoids two sources configuring the same listener. A future native integration would need
controller translation, data-plane support and per-resource status for these membership rules.
An operator should never replay the database into ConfigMaps or reconcile credentials by writing SQL.

### Write controls and rollout

- Set `UI_FILE_READ_ONLY=true` to reject admin writes to the baseline and file-based cost catalog.
  Database resource writes still work in hybrid mode. Mount the ConfigMap directory read-only
  without `subPath` so projected file updates reach the watcher.
- Set `UI_READ_ONLY=true` on serving-only replicas to block all admin configuration mutations.
  Keep `config.storage.mode: hybrid` so they still load and watch the overlay. The separate
  `mode: readOnly` selects a file-only configuration. Admin read-only access still exposes sensitive
  configuration and does not make the SQL connection read-only. Startup migrations and shared
  session initialization can write to PostgreSQL.
- The API rejects a database policy that duplicates a file-owned policy. Both tiers must use
  identical baselines. Give unrelated gateways separate databases because the resource table is
  keyed by kind and ID without a deployment identifier. Protect backups and PostgreSQL credentials.
- The CLI's `--validate-only` checks the file in isolation. Before a rollout, start a canary
  with the proposed file and an isolated copy of the target database to catch conflicts. Avoid
  reusing production credentials or traffic in that check.
- Add memberships to every serving replica before issuing keys. For removal, revoke keys first,
  verify denial on all replicas, then remove the membership. Never rely on an invalid file to revoke access.
  Rolling back a ConfigMap leaves database changes intact.
- Inspect each pod's `GET /api/runtime`. The UI reports `configStoreMode`, `configReadOnly` and
  `fileReadOnly` under `ui`. Compare `configReload.appliedDatabaseGeneration` with the intended
  database generation and require `configReload.synchronized`. The value comes from the snapshot
  used by the last successful local load. A failed reload preserves the previous generation.
  Equal generations do not attest to identical files. Track the ConfigMap revision separately and
  probe model access before returning a lagging pod to service. A normal readiness probe does
  not check that all replicas have reached the same revision. For urgent revocations, remove
  lagging pods from service until the denial is verified.
