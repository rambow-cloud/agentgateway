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
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o enterprise ./controller/cmd/enterprise
docker build -f controller/cmd/enterprise/Dockerfile -t "$IMAGE" .
helm upgrade --install access controller/install/helm/agentgateway-enterprise \
  --namespace red --set-string image="$IMAGE"
```

The chart installs four cluster-visible CRD definitions with namespaced objects.
Manage CRD upgrades separately from Helm upgrades. The service account can
request TokenReview and SubjectAccessReview at cluster scope. Its data permissions
are restricted to the release namespace. It can read, create and update Secrets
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

## Management UI

```sh
kubectl -n red port-forward deployment/access-access 8080:8080
```

Open http://127.0.0.1:8080/ with a short-lived Kubernetes bearer token trusted
for audience enterprise.agentgateway.dev. Set the chart audience for an existing
identity integration. The default loopback endpoint supports local forwarding.
For a Service on 443, set tlsSecret to a TLS Secret and rotate by restarting
the Deployment. Use network policies to constrain access.

The UI checks both native Kubernetes permissions and an explicit management
grant on every request. It keeps the token in memory. Manage RBACPolicy through
Kubernetes only. Direct Kubernetes writes follow Kubernetes RBAC and admission
policies. For GitOps, declaratively manage the source CRDs and grant view-only
access. The UI writes only UI-owned resources, requires the resource version
for changes and rejects external ownership and Argo CD or Flux markers. Set
enterprise.agentgateway.dev/gitops on a source before transferring ownership.
Do not let GitOps reconcile the generated policy or Secret.

The embedded editor supports JSON specs for policies, role bindings and
budgets, plus read-only management grants. This first Kubernetes implementation
uses namespaced virtual-key bindings, monthly USD or token budgets and a
dedicated editor. It does not install Solo CRDs, cluster-wide runtime roles,
an OIDC login flow or a second writable copy of Gateway and HTTPRoute. Check
Ready on the enterprise policy and the native parent's conditions. Attached
means the controller accepted the current policy generation. Inspect xDS
acknowledgements and probe the serving gateway separately.

## Reproduce the integration test

Set KUBEBUILDER_ASSETS to the directory containing kube-apiserver and etcd.
The browser check also needs the UI's Playwright dependencies and Chromium.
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
