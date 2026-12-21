# Kubernetes management and policy enforcement

See the [Chinese installation guide](../../deploy/enterprise/KUBERNETES.md) for the three release images, Gateway API example and deployment order.

The [Standalone guide](../standalone-rbac/README.md) covers a file and PostgreSQL
deployment, including a pod running that deployment. With Gateway API, Kubernetes
owns desired state. The companion watches the namespace, reconciles a native
AgentgatewayPolicy and a digest-only Secret, and reports attachment status. The
existing agentgateway controller translates these resources to Delta xDS.
PostgreSQL holds runtime counters and ledger entries. The companion has no
database credentials.

## Installation

Use the Gateway API controller, its CRDs and a proxy built from this revision.
Use one companion release per trusted namespace. First build the image from
the repository root and publish it to your own registry.

```sh
deploy/enterprise/images.sh build
docker tag local/agentgateway-enterprise:local-dev "$IMAGE"
docker push "$IMAGE"
helm upgrade --install access controller/install/helm/agentgateway-enterprise \
  --namespace red --set-string image="$IMAGE"
```

The chart installs four cluster-visible CRD definitions with namespaced objects.
Manage CRD upgrades separately from Helm upgrades. Only the optional UI service account can
request TokenReview and SubjectAccessReview at cluster scope. Both service accounts have data permissions
restricted to the release namespace. Only the reconciler can read, create and update Secrets
there. Isolate unrelated workloads and secrets in separate namespaces. Use
admission controls to reserve generated names beginning with agw-access- and
the metadata keys agwBinding and agwNative for this controller. Keep the
native controller name at agentgateway.dev/agentgateway.

Set the following fields on the Gateway API proxy through its deployment
parameters. Keep its existing xDS settings, mount private persistent storage
per replica and inject DATABASE_URL from a Kubernetes Secret. Use a dedicated
PostgreSQL database per cluster. Do not enable hybrid storage or define local
team budgets in this mode.

```yaml
config:
  database:
    url: "${DATABASE_URL}"
  metering:
    gateway: red-ingress
    priceVersion: production
    outbox: /var/lib/agentgateway/usage
```

Use a dedicated AI HTTPRoute named chat. Apply [resources.yaml](resources.yaml)
with kubectl in that namespace after replacing the example digest and group.
Stage routes privately until policies are attached and an unauthorized probe
fails. A policy targets only the identically named local HTTPRoute. The role
binding grants a role to virtual keys. Deleting a binding or referenced budget
leaves a denial policy. Deleting the policy itself removes the protection.
Do not grant policy write access to untrusted tenants. Verify that unrelated
policies cannot override authentication. A traffic role alone does not confer
management access.

Costs and limits are attributed to the actual route namespace and route name.
All routes referencing a budget in that namespace share the monthly limit.
The default scope is `Namespace`. For personal limits, set the budget's
`spec.scope: User` and assign the same stable `user` on each of a person's
`spec.subjects` entries in the role binding. A missing user denies the binding.
Only trusted provisioners should write these identities. The ledger uses this user
instead of the virtual key name for personal budgets. Use a new budget name for
changed limits. Follow the [ledger migration procedure](../standalone-rbac/OPERATIONS.md#personal-budgets-and-allocation),
apply updated CRDs, upgrade gateways and the Operator, and only then create User budgets.
The reservation and overage rules in the Standalone guide apply. A budgeted
AI request without a metering backend fails closed. Deploy the new proxy
before publishing any budgeted policy. Older proxies do not enforce the new
metadata. PostgreSQL connectivity is required at startup.

## Shared management UI

Upgrade the image and chart together. The reconciler no longer serves a token
form on port 8080. Enable `ui.enabled` and supply `tlsSecret` to run the
existing React build and its API on one HTTPS Service (`access-ui:443` for
release access). Use `ui.features.costManagement=true` for Virtual Keys and
budget management. Both flags default to false. See the
[installation steps](../../deploy/enterprise/KUBERNETES.md#启用共用管理界面).

Both deployments serve the same UI bundle. The API maps authorized namespace
inventory onto the gateway resource contract. Update the RBAC policy CRD
before adding the `inventory` grant. Also grant native list access for each
allowed collection. Native list access exposes the full objects to kubectl.
Keep credentials in Secrets. The console returns only inventory metadata.
Optionally set `ui.playgroundOrigin` to the public HTTPS inference origin.

Protect /ui/ and /api/ on the same origin with an OIDC proxy. Strip client
Authorization headers, forward only a per-user bearer token accepted by
Kubernetes for the configured audience, verify upstream TLS and block other
ingress. Do not enable CORS. Preserve If-Match and X-Requested-With.
The API checks Kubernetes permissions and explicit management grants. Grant
changes stay in Kubernetes. External and GitOps resources are read-only.
Set enterprise.agentgateway.dev/gitops before transferring ownership.
Do not let GitOps reconcile generated policies or Secrets. Check the policy
and parent conditions, then probe the gateway to verify data plane convergence.

## Reproduce the integration test

Set KUBEBUILDER_ASSETS to the directory containing kube-apiserver and etcd.
For the browser check run `(cd ui && pnpm install --frozen-lockfile && pnpm build && pnpm exec playwright install chromium)`. Set AGW_SCREENSHOTS to an absolute directory for screenshots.
To compare both consoles, set AGW_STANDALONE_URL to the local admin UI URL
of a disposable Standalone deployment using the same build, hybrid storage,
RBAC enabled, one gateway named ingress and a model named team/fast.
Use a private loopback admin listener with ADMIN_UI_ENABLED=true.
Use an absolute AGENTGATEWAY_BIN path and a fresh, disposable PostgreSQL
database for the live proxy check. The following example assumes a local
PostgreSQL server accepting the current user and an envtest tools directory.
Create a new database for each run and remove it when finished.

```sh
createdb agw_proxy_test
KUBEBUILDER_ASSETS=/path/to/envtest \
  AGW_TEST_TENANT_DATABASE_URL=postgresql://localhost/agw_proxy_test \
  AGW_TEST_BROWSER=1 AGENTGATEWAY_BIN="$PWD/target/debug/agentgateway" \
  go test -count=1 -v ./controller/pkg/enterprise
```

The test starts an isolated Kubernetes API server and two namespace controllers.
It uses real service-account tokens, browser CRUD, the repository policy
translator, a local Delta ADS fixture and the Rust proxy. The test supplies
native attachment conditions and the test listener, route and model backend.
After an ACK it stops ADS and verifies continued routing and denial of revoked keys.
See the [recovery guide](../standalone-rbac/OPERATIONS.md) for failure handling.
It does not run a cluster scheduler, external ingress or cloud load balancer.
