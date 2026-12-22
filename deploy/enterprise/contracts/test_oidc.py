import json
import os
from pathlib import Path
import subprocess
import sys
import unittest

import yaml

HERE = Path(__file__).resolve().parent
CHART = HERE.parents[2] / "controller/install/helm/agentgateway-enterprise"


def render(*args):
    data = subprocess.check_output([
        "helm", "template", "test", str(CHART), "--set", "image=test,tlsSecret=tls,ui.enabled=true", *args
    ], stderr=subprocess.PIPE)
    return list(yaml.safe_load_all(data))


def resource(docs, kind, name):
    return next(d for d in docs if d["kind"] == kind and d["metadata"]["name"] == name)


def settings(docs):
    cm = resource(docs, "ConfigMap", "enterprise-agentgateway-ui-rbac-config")
    return json.loads(cm["data"]["config"])


class OIDC(unittest.TestCase):
    def test_official_values(self):
        reference = json.loads((Path(os.environ["AGW_CONTRACTS"]) / "kubernetes-oidc.json").read_bytes())
        docs = render("-f", HERE / "oidc.yaml")
        self.assertEqual(settings(docs), settings(reference))
        self.assertFalse(any(d["kind"] == "ClusterRole" and d["metadata"]["name"].endswith("-ui") for d in docs))

        def config(manifests, name):
            pods = resource(manifests, "Deployment", name)["spec"]["template"]["spec"]
            env = {e["name"]: e["value"] for c in pods["containers"] for e in c["env"]
                   if "OIDC" in e["name"] or e["name"] in {
                       "CLIENT_ID", "RBAC_CONFIG_MAP_NAME", "MANAGEMENT_RBAC_MODE",
                       "MANAGEMENT_RBAC_USER_CLAIM", "MANAGEMENT_RBAC_GROUPS_CLAIM",
                       "MANAGEMENT_RBAC_TRACE_METADATA_ALLOWLIST",
                       "AGENTGATEWAY_COST_WRITES_ENABLED"}}
            mounts = [m for c in pods["containers"] for m in c.get("volumeMounts", []) if "oidc" in m["name"]]
            return env, mounts

        self.assertEqual(config(docs, "test-ui"), config(reference, "enterprise-agentgateway-ui"))
        secret = resource(docs, "Secret", "enterprise-agentgateway-ui-oidc-secret")
        self.assertEqual(list(secret["data"]), ["clientSecret"])
        docs.remove(secret)
        self.assertNotIn("BACKEND_CLIENT_SECRET", str(docs))
        self.assertNotIn(secret["data"]["clientSecret"], str(docs))

    def test_autoauth_reference(self):
        docs = json.loads((Path(os.environ["AGW_CONTRACTS"]) / "kubernetes-autoauth.json").read_bytes())
        spec = resource(docs, "Deployment", "enterprise-agentgateway-ui")["spec"]
        self.assertEqual(spec["replicas"], 1)
        env = {c["name"]: {e["name"]: e.get("value") for e in c["env"]}
               for c in spec["template"]["spec"]["containers"]}
        backend, idp = env["ui-backend"], env["idp"]
        self.assertEqual(idp["PROFILE_SET"], "kagent-enterprise")
        self.assertEqual(backend["AUTO_AUTH_ENABLED"], "true")
        self.assertEqual(backend["AUTO_AUTH_IDP_BASE_URL"], idp["ISSUER"])
        self.assertEqual(backend["KAGENT_ENTERPRISE_UI_OIDC_ISSUER"], idp["ISSUER"])
        self.assertEqual(backend["MANAGEMENT_RBAC_USER_CLAIM"], "sub")
        self.assertEqual(backend["MANAGEMENT_RBAC_GROUPS_CLAIM"], "Groups")
        self.assertEqual(settings(docs)["defaultRoles"], [])

    def test_production_preflight(self):
        def preflight(data, message):
            result = subprocess.run([sys.executable, HERE / "check_oidc.py", "agentgateway-system"],
                                    input=data, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0 if message == "checked offline" else 1)
            self.assertIn(message, result.stdout + result.stderr)
            self.assertNotIn("private-sample", result.stdout + result.stderr)
            self.assertNotIn("cHJpdmF0ZS1zYW1wbGU=", result.stdout + result.stderr)

        upstream = Path(os.environ["AGW_CONTRACTS"]) / "kubernetes-autoauth.json"
        preflight(yaml.safe_dump_all(json.loads(upstream.read_text())), "autoAuth")
        preflight(yaml.safe_dump_all(render()), "TokenReview")
        args = ["--namespace", "agentgateway-system", "--set", "ui.oidc.issuer=https://id.example,"
                "ui.backend.oidc.secretRef=external,ui.backend.oidc.secretKey=key"]
        manifests = yaml.safe_dump_all(render(*args))
        preflight(manifests, "matching backend Secret")
        secret = "---\nkind: Secret\nmetadata: {name: external}\ndata: {key: cHJpdmF0ZS1zYW1wbGU=}\n"
        preflight(manifests + secret, "checked offline")
        preflight(manifests + secret.replace("key:", "wrong:"), "empty OIDC")
        preflight(manifests + secret.replace("name:", "namespace: other, name:"), "matching backend Secret")
        preflight(manifests.replace("https://", "http://") + secret, "HTTPS")
        preflight(manifests.replace("enterprise-agentgateway-ui-backend", "enterprise-agentgateway-ui") + secret,
                  "separate public")
        preflight(yaml.safe_dump_all(render(*args, "--set", "ui.backend.oidc.secret=private-sample")), "checked offline")
        preflight("broken: [private-sample", "Invalid manifests")

    def test_trace_paths(self):
        key = "ui.rbac.traces.metadataAllowlist"
        for paths in (None, [], ["gen_ai.request.user", "department.name"]):
            docs = render("--set", "ui.oidc.issuer=https://id.example", "--set-json",
                          f"{key}={json.dumps(paths)}")
            pod = resource(docs, "Deployment", "test-ui")["spec"]["template"]["spec"]
            env = {e["name"]: e.get("value") for c in pod["containers"] for e in c["env"]}
            self.assertEqual(json.loads(env["MANAGEMENT_RBAC_TRACE_METADATA_ALLOWLIST"]), paths or [])
        for invalid in ['"url.query"', '{}', '[123]', '[null]']:
            with self.assertRaises(subprocess.CalledProcessError):
                render("--set", "ui.oidc.issuer=https://id.example", "--set-json", f"{key}={invalid}")

    def test_reference_and_role_merge(self):
        base = ["--set", "ui.oidc.issuer=https://id.example,ui.backend.oidc.secretRef=custom,"
                "ui.oidc.audience=api,ui.oidc.additionalScopes[0]=groups,ui.rbac.roleMapping.roleMappings.dev=global.Reader"]
        docs = render(*base)
        self.assertFalse(any(d["kind"] == "Secret" for d in docs))
        pod = resource(docs, "Deployment", "test-ui")["spec"]["template"]["spec"]
        self.assertEqual(pod["containers"][0]["readinessProbe"]["httpGet"],
                         {"scheme": "HTTPS", "port": "https", "path": "/ui/login"})
        self.assertIn({"secretName": "custom"}, [v["secret"] for v in pod["volumes"]])
        env = {e["name"]: e.get("value") for e in pod["containers"][0]["env"]}
        self.assertEqual(env["ADDITIONAL_OIDC_SCOPES"], "groups")
        self.assertEqual(env["KAGENT_ENTERPRISE_UI_OIDC_AUDIENCE"], "api")
        roles = settings(docs)
        self.assertEqual(roles["roleMappings"]["admins"], "global.Admin")
        self.assertEqual(roles["roleMappings"]["dev"], "global.Reader")
        self.assertEqual(roles["defaultRoles"], [])
        for value in [[], ["global.Reader"]]:
            docs = render(*base, "--set-json", "ui.rbac.roleMapping.defaultRoles=" + json.dumps(value))
            self.assertEqual(settings(docs)["defaultRoles"], value)
        for override in ["ui.rbac.roleMapping.defaultRoles=false", "ui.rbac.roleMapping.defaultRoles[0]=1",
                         "ui.backend.oidc.secretRef=", "ui.oidc.clientId=", "ui.rbac.mode=invalid"]:
            with self.assertRaises(subprocess.CalledProcessError):
                render(*base, "--set", override)

    def test_fine_grained(self):
        with self.assertRaises(subprocess.CalledProcessError):
            render("--set", "ui.rbac.mode=fine-grained")
        docs = render("-f", HERE / "oidc.yaml", "--set", "ui.rbac.mode=fine-grained")
        inventory = resource(docs, "ClusterRole", "default-test-inventory")
        policy = [r for r in inventory["rules"] if "enterpriseagentgateway.solo.io" in r["apiGroups"] and r["resources"][0].startswith("enterpriseagentgatewayrbacpolicies")]
        self.assertEqual([r["verbs"] for r in policy], [["list", "watch"], ["update"]])
        self.assertEqual(policy[1]["resources"], ["enterpriseagentgatewayrbacpolicies/status"])
        for name in ("test-ui", "test-access"):
            self.assertNotIn("enterpriseagentgateway.solo.io", str(resource(docs, "Role", name)))
        self.assertFalse(any(set(r["verbs"]) - {"list", "get"} for r in resource(docs, "Role", "test-ui")["rules"]))

    def test_scope(self):
        base = ["-f", HERE / "oidc.yaml", "--namespace", "ui", "--set", "ui.controller.namespace=ctrl"]
        def namespaces(docs):
            pod = resource(docs, "Deployment", "test-ui")["spec"]["template"]["spec"]
            return [e["value"] for e in pod["containers"][0]["env"] if e["name"] == "WATCH_NAMESPACES"]
        docs = render(*base)
        self.assertEqual(namespaces(docs), [])
        role = resource(docs, "ClusterRole", "ui-test-inventory")
        self.assertTrue(all(r["verbs"] == ["list"] for r in role["rules"]))
        self.assertNotIn("secrets", str(role))
        for name in ("agentgatewaypolicies", "enterpriseagentgatewaypolicies"):
            self.assertTrue(any(name in r["resources"] for r in role["rules"]))
        scoped = ["--set-json", 'ui.kubernetes.watchNamespaces=["a","b","a"]']
        docs = render(*base, *scoped)
        self.assertEqual(namespaces(docs), ["a,b,ctrl,ui"])
        for kind in ("Role", "RoleBinding"):
            roles = [d for d in docs if d["kind"] == kind and d["metadata"]["name"] == "ui-test-inventory"]
            self.assertEqual(sorted(r["metadata"]["namespace"] for r in roles), ["a", "b", "ctrl", "ui"])
            for role in roles:
                if kind == "RoleBinding":
                    self.assertEqual(role["subjects"], [{"kind": "ServiceAccount", "name": "test-ui", "namespace": "ui"}])
                else:
                    self.assertTrue(all(r["verbs"] == ["list"] for r in role["rules"]))
        self.assertFalse(any(d["kind"] == "ClusterRole" and "httproutes" in str(d) for d in docs))
        with self.assertRaises(subprocess.CalledProcessError):
            render(*scoped)
        for bad in ('[""]', '["x,y"]', '"all"', '["A"]', '[12]'):
            with self.assertRaises(subprocess.CalledProcessError):
                render(*base, "--set-json", "ui.kubernetes.watchNamespaces=" + bad)

    def test_key_set_scope(self):
        args = ["-f", HERE / "oidc.yaml", "--namespace", "ui", "--set", "ui.features.costManagement=true"]
        for writes, verbs in [("false", ["list"]), ("true", ["list", "get", "create", "update"])]:
            docs = render(*args, "--set", "ui.features.costManagementWrites=" + writes,
                          "--set-json", 'ui.kubernetes.watchNamespaces=["team-a"]')
            grants = {d["metadata"].get("namespace"): r["verbs"] for d in docs
                      if d["kind"] in ("Role", "ClusterRole") and d["metadata"]["name"] == "ui-test-inventory"
                      for r in d["rules"] if "secrets" in r["resources"]}
            self.assertEqual(grants, {"ui": verbs, "team-a": verbs})

    def test_connectors(self):
        def env(*args):
            docs = render("-f", HERE / "oidc.yaml", *args)
            pod = resource(docs, "Deployment", "test-ui")["spec"]["template"]["spec"]
            return {e["name"]: e.get("value") for e in pod["containers"][0]["env"]}

        service = "AGENTGATEWAY_IDENTITY_SERVICE"
        feature = "PRODUCT_AGENTGATEWAY_FEATURES_CONNECTORS_ENABLED"
        self.assertFalse({service, feature} & env().keys())
        enabled = "ui.features.connectors=true"
        self.assertEqual(env("--set", enabled)[service], "enterprise-agentgateway-identity")
        custom = env("--set", enabled + ",ui.controller.serviceName=custom")
        self.assertEqual((custom[feature], custom[service]), ("true", "custom-identity"))
        with self.assertRaises(subprocess.CalledProcessError):
            render("--set", enabled)
        with self.assertRaises(subprocess.CalledProcessError):
            env("--set-string", enabled)

    def test_upgrade_without_cluster(self):
        for mode in ("coarse", "fine-grained"):
            docs = render("-f", HERE / "oidc.yaml", "--set", f"ui.cluster=null,ui.rbac.mode={mode}")
            pod = resource(docs, "Deployment", "test-ui")["spec"]["template"]["spec"]
            self.assertIn({"name": "LOCAL_CLUSTER_NAME", "value": "mgmt-cluster"}, pod["containers"][0]["env"])

    def test_existing_proxy(self):
        docs = render()
        self.assertIn("tokenreviews", str(resource(docs, "ClusterRole", "default-test-ui")))
        self.assertNotIn("KAGENT_ENTERPRISE_UI_OIDC_ISSUER", str(docs))
        for issuer in ["", "https://id.example"]:
            docs = render("--set", "ui.features.costManagementWrites=false,ui.oidc.issuer=" + issuer)
            pod = resource(docs, "Deployment", "test-ui")["spec"]["template"]["spec"]
            self.assertIn({"name": "AGENTGATEWAY_COST_WRITES_ENABLED", "value": "false"},
                          pod["containers"][0]["env"])
        with self.assertRaises(subprocess.CalledProcessError):
            render("--set-string", "ui.features.costManagementWrites=false")

    def test_backend_extra_env(self):
        secret = {"valueFrom": {"secretKeyRef": {"name": "directory", "key": "url"}}}
        docs = render("-f", HERE / "oidc.yaml", "--set-json",
                      "ui.backend.extraEnvs.AGW_DIRECTORY_URL=" + json.dumps(secret))
        pod = resource(docs, "Deployment", "test-ui")["spec"]["template"]["spec"]
        self.assertIn({"name": "AGW_DIRECTORY_URL", **secret}, pod["containers"][0]["env"])
        self.assertNotIn("AGW_DIRECTORY_URL", str(resource(docs, "Deployment", "test-access")))

    def test_budget_namespaces(self):
        base = ["-f", HERE / "oidc.yaml", "--namespace", "console", "--set", "ui.features.costManagement=true"]
        name = "console-test-budget-namespaces"
        for extra, rule in [([], {"verbs": ["list"]}),
                            (["--set-json", 'ui.kubernetes.watchNamespaces=["a","b"]'],
                             {"verbs": ["get"], "resourceNames": ["a","b","console"]})]:
            docs = render(*base, "--set", "ui.features.costManagementWrites=true", *extra)
            self.assertEqual(resource(docs, "ClusterRole", name)["rules"],
                             [{"apiGroups": [""], "resources": ["namespaces"], **rule}])
            self.assertEqual(resource(docs, "ClusterRoleBinding", name)["subjects"],
                             [{"kind":"ServiceAccount", "name":"test-ui", "namespace":"console"}])
        docs = render(*base, "--set", "ui.features.costManagementWrites=false")
        self.assertFalse(any(d["metadata"]["name"] == name for d in docs))

    def test_dimension_permissions(self):
        base = ["-f", HERE / "oidc.yaml", "--namespace", "console", "--set", "ui.controller.namespace=ctrl"]
        for writes in ("true", "false"):
            docs = render(*base, "--set", "ui.features.costManagement=true,ui.features.costManagementWrites="+writes)
            role = resource(docs, "Role", "console-test-dimensions")
            self.assertEqual(role["metadata"]["namespace"], "ctrl")
            self.assertEqual(role["rules"], [{"apiGroups": [""], "resources": ["configmaps"],
                "resourceNames": ["agentgateway-enterprise-budget-dimensions"],
                "verbs": ["get","update"] if writes=="true" else ["get"]}])
            binding = resource(docs, "RoleBinding", "console-test-dimensions")
            self.assertEqual(binding["subjects"], [{"kind":"ServiceAccount", "name":"test-ui", "namespace":"console"}])
            env = resource(docs, "Deployment", "test-ui")["spec"]["template"]["spec"]["containers"][0]["env"]
            self.assertIn({"name":"AGENTGATEWAY_NAMESPACE","value":"ctrl"},env)
            self.assertIn({"name":"RELEASE_NAMESPACE","value":"console"},env)
        docs = render(*base, "--set", "ui.features.costManagement=false")
        self.assertFalse(any(d["metadata"]["name"] == "console-test-dimensions" for d in docs))

    def test_budget_discovery_permissions(self):
        for enabled, writes in ((False, True), (True, False), (True, True)):
            docs = render("-f", HERE / "oidc.yaml", "--set",
                          f"ui.features.costManagement={str(enabled).lower()},ui.features.costManagementWrites={str(writes).lower()}")
            rules = [r for d in docs if d["kind"] in ("Role", "ClusterRole")
                     for r in d["rules"] if r["apiGroups"] == ["enterpriseagentgateway.solo.io"]
                     and "enterpriseagentgatewaybudgets" in r["resources"]]
            self.assertEqual(bool(rules), enabled)
            for rule in rules:
                self.assertEqual(rule["verbs"], ["list","get","create","update","delete"] if writes else ["list"])


class BudgetUsage(unittest.TestCase):
    def test_clickhouse(self):
        args = ["-f", HERE / "oidc.yaml"]
        self.assertNotIn("clickhouse", str(render(*args)))
        traces = render(*args, "--set", "ui.backend.clickhouse.address=traces")
        self.assertIn("/etc/clickhouse-config", str(resource(traces,"Deployment","test-ui")))
        self.assertNotIn("virtualkeys", str(traces))
        args += ["--set", "ui.features.costManagement=true"]
        name = "enterprise-agentgateway-ui-clickhouse-connection"
        docs = render(*args)
        self.assertEqual(resource(docs, "Secret", name)["stringData"], {
            "address": "test-clickhouse.default.svc.cluster.local", "port": "9000",
            "database": "agwe", "username": "default", "password": "password",
        })

        def template(docs):
            return resource(docs, "Deployment", "test-ui")["spec"]["template"]

        external = render(*args, "--set", "ui.clickhouse.external.enabled=true,ui.clickhouse.external.address=ch.example,"
                          "ui.clickhouse.external.tls.ca=pem,ui.backend.clickhouse.password=example-credential")
        secret = resource(external, "Secret", name)["stringData"]
        self.assertEqual([secret[k] for k in ("address", "port", "tls", "ca.crt")],
                         ["ch.example", "9440", "true", "pem"])
        self.assertNotIn("example-credential", str(template(external)))
        self.assertNotEqual(template(docs)["metadata"]["annotations"]["checksum/clickhouse"],
                            template(external)["metadata"]["annotations"]["checksum/clickhouse"])
        byo = render(*args, "--set", "ui.backend.clickhouse.generateConfig=false,ui.backend.clickhouse.secretRef=analytics")
        self.assertNotIn(name, str(byo))
        pod = template(byo)["spec"]
        self.assertIn({"name": "clickhouse-config", "secret": {"secretName": "analytics"}}, pod["volumes"])
        self.assertIn({"name": "clickhouse-config", "mountPath": "/etc/clickhouse-config", "readOnly": True},
                      pod["containers"][0]["volumeMounts"])

    def test_upgrade_from_release_without_clickhouse(self):
        for enabled in ("false", "true"):
            docs = render("-f", HERE / "oidc.yaml", "--set",
                          f"ui.enabled={enabled},ui.features.costManagement=true,"
                          "ui.clickhouse=null,ui.backend.clickhouse=null")
            self.assertNotIn("clickhouse", str(docs))


class AdminRecovery(unittest.TestCase):
    def test_preflight(self):
        sample = yaml.safe_load((HERE / "samples/admins.yaml").read_text())

        def allowed(stage, group="platform-admins"):
            result = subprocess.run([
                "jq", "-e", "--arg", "group", group, "--arg", "ns", "agentgateway-system",
                "--arg", "stage", stage, "-f", HERE / "admin.jq"
            ], input=json.dumps(sample), text=True, capture_output=True)
            self.assertIn(result.returncode, (0, 1), result.stderr)
            return result.returncode == 0

        self.assertTrue(allowed("before"))
        self.assertFalse(allowed("before", "other"))
        self.assertFalse(allowed("ready"))
        sample["metadata"]["generation"] = 2
        condition = {"type": "Accepted", "status": "True", "observedGeneration": 1}
        sample["status"] = {"observedGeneration": 2, "conditions": [condition]}
        self.assertFalse(allowed("ready"))
        condition["observedGeneration"] = 2
        self.assertTrue(allowed("ready"))
        sample["spec"]["grants"][0]["accessLevel"] = "view"
        self.assertFalse(allowed("before"))
