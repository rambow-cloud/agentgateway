# Navigation checks for #334

The Chromium captures in this directory use the same production UI build. The Standalone test serves that build alongside the Rust admin API with hybrid PostgreSQL storage. The Kubernetes test serves it from the controller with an isolated envtest API server and etcd. Both use synthetic resources. The role and enabled services differ between the two test sessions.

| View | Standalone | Kubernetes |
| --- | --- | --- |
| Primary navigation | [Routes](standalone/routes.json) | [Routes](kubernetes/routes.json) |
| Settings | [Desktop](standalone/settings-ui.png) · [Mobile](standalone/settings-mobile.png) · [Dark](standalone/settings-UI-390.png) | [Desktop](kubernetes/settings-ui.png) · [Mobile](kubernetes/settings-mobile.png) |
| Destinations | [Backend](standalone/destinations.png) | [Inventory](kubernetes/destinations.png) |
| Models | [Inventory](standalone/models.png) · [Mobile editor](standalone/models-mobile.png) | [Inventory](kubernetes/models.png) |

[Providers](standalone/providers.png) shows the empty state for this file fixture. [Audit log](standalone/audit-fixture.png) uses synthetic audit responses to illustrate directory names and raw IDs. Gray rectangles mask identity fields. The version shown in the sidebar comes from the local test executable.

The shared browser test in `controller/pkg/enterprise/browser.cjs` captures the main views when `AGW_SCREENSHOTS` is set. The UI suite in `ui/tests/e2e/ui.spec.ts` covers additional roles, revocation, editor links and browser history. See [#334](https://github.com/rambow-cloud/agentgateway/issues/334) for the previous release and official references.
