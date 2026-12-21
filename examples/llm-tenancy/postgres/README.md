# PostgreSQL and a managed tenant baseline

Use the [standalone file](config.yaml) for a local gateway and the [Helm values](values.yaml)
for the same policy on two Kubernetes replicas. Both start with strict authentication,
a file-owned membership tree and no usable client keys. The file owns the two public models.
PostgreSQL holds the scoped keys issued by operators and their optional narrower grants.
The example disables database request logging. See the [ownership decision](../../../architecture/tenant-configuration.md#kubernetes-ownership)
before combining this with a Gateway API deployment.

## Run locally

Build the [UI and gateway](../../../architecture/tenant-configuration.md#keeping-the-schema-and-ui-aligned).
Set `DATABASE_URL` to a dedicated PostgreSQL database and `OPENAI_API_KEY` to the provider key.
For local testing, the [PostgreSQL Compose example](../../llm-ollama-postgres/docker-compose.yaml)
provides a server with development credentials. Use a fresh database for these replicas.
The gateway runs migrations on startup. Use a direct PostgreSQL connection or session pooling for LISTEN.

```sh
ADMIN_UI_ENABLED=true ADMIN_ADDR=127.0.0.1:15000 UI_FILE_READ_ONLY=true \
  target/debug/agentgateway -f examples/llm-tenancy/postgres/config.yaml
```

Open `http://127.0.0.1:15000/ui/` and use **API Keys → New scoped LLM key**.
Select `acme / engineering / bob`, save and copy the one-time secret to `CLIENT_KEY`.
The first command below should return only `team/fast`. The second reports this process's last reload.

```sh
curl -fsS http://127.0.0.1:4000/v1/models -H "Authorization: Bearer $CLIENT_KEY"
curl -fsS http://127.0.0.1:15000/api/runtime | jq '.configReload'
```

For a repeatable two-process test, set `AGW_TEST_TENANT_DATABASE_URL` to a **disposable, empty**
PostgreSQL database. Run from the repository root with Python 3 on a system supporting symbolic links. The test starts two gateways, runs
migrations, creates and revokes a key, simulates ConfigMap rotations, exercises stale writes and reload recovery, and leaves the
database in place. It only queries model lists and needs no provider credential.

```sh
python3 examples/llm-tenancy/postgres/verify.py
```

## Choosing where to edit memberships

The supplied file keeps the entire `llm.policies.tenancy` policy under deployment review.
To let trusted admins manage the tree through the UI instead, start a **new, isolated deployment**
with that policy omitted and no global or local keys. Keep strict authentication and `keys: []`
in the file. Keep traffic off the deployment during setup.

1. In **LLM Policies → Tenant model access**, paste the YAML starting at `organizations:` from
   this example, without the outer `tenancy:` key. Save and verify the resource source is
   `database` in `GET /api/config/resources/llm.policy`.
2. Create scoped keys, verify the expected grants on every replica, then admit traffic.
   Deleting a membership still referenced by a key fails validation. Revoke the keys first.
3. Protect policy edits with management access controls. Removing the whole policy can restore
   ordinary global-key authentication. Keep the file-owned variant when the operator must enforce tenancy.

## Run on Kubernetes

Create a Secret named `tenant-gateway` in the release namespace through your secret manager.
Supply the keys `DATABASE_URL` and `OPENAI_API_KEY`. Use a PostgreSQL endpoint with certificate
verification and a dedicated database for each independent deployment. Set `GATEWAY_IMAGE` to
an image built from this revision with the UI enabled.

```sh
helm upgrade --install tenant-gateway controller/install/helm/agentgateway-standalone \
  -f examples/llm-tenancy/postgres/values.yaml --set-string image="$GATEWAY_IMAGE"
kubectl port-forward deployment/tenant-gateway 15000:15000 4000:4000
```

The ClusterIP Service exposes the LLM listener on port 80. The admin listener stays on loopback.
Restrict pod port-forward access to trusted operators. Both replicas can handle authorized writes
through that listener. For a dedicated management deployment, add `UI_READ_ONLY=true` to the
serving deployment and keep it unset on the management deployment. Use the same baseline and
database for both and keep management pods out of the public Service.

The database view under **Raw configuration** shows the last applied database generation on
the responding process. Check each pod directly during rollout. A Service may return a different
pod on each request. Updating the Secret requires a pod restart because its values come from
the environment.
