import json
import os
from pathlib import Path
import subprocess
import unittest

import yaml

from verify import render

CHART = Path(__file__).resolve().parents[3] / "controller/install/helm/agentgateway-enterprise"
NAME = "agentgateway-enterprise-budget-dimensions"


def dimensions(docs):
    return [d for d in docs if d["kind"] == "ConfigMap" and d["metadata"]["name"] == NAME]


class BudgetDimensions(unittest.TestCase):
    def test_defaults(self):
        root = Path(os.environ["AGW_CONTRACTS"])
        reference, = dimensions(json.loads((root / "kubernetes.json").read_bytes()))
        actual, = dimensions(render(CHART, "--set", "image=test"))
        self.assertEqual(actual["metadata"]["namespace"], reference["metadata"]["namespace"])
        self.assertEqual(actual["data"], reference["data"])
        self.assertFalse(dimensions(render(CHART, "--set", "image=test,budgetDimensions.enabled=false")))

    def test_database_settings(self):
        root = Path(os.environ["AGW_CONTRACTS"])
        chart = CHART.parent / "agentgateway"
        def settings(docs):
            return [env for d in docs if d["kind"] == "Deployment"
                    for c in d["spec"]["template"]["spec"]["containers"] for env in c.get("env", [])
                    if env["name"].startswith("AGW_DATABASE_") or env["name"] == "AGW_BUDGET_BACKEND"]
        for filename, args in [("kubernetes", []), ("kubernetes-oidc", ["-f", Path(__file__).with_name("postgres.yaml")])]:
            reference = settings(json.loads((root / (filename + ".json")).read_bytes()))
            self.assertEqual(len(reference), 4 if args else 1)
            self.assertEqual(settings(render(chart, *args)), reference)
        for invalid in ("budgets.backend=postgres", "budgets.backend=other", "database.maxConnections=5",
                        "database.url.secretName=db", "database.url.secretKey=url",
                        "database.url.secretName=db,database.url.secretKey=url,database.maxConnections=0",
                        "database.url.secretName=db,database.url.secretKey=url,database.maxConnections=4294967296"):
            with self.assertRaises(subprocess.CalledProcessError):
                render(chart, "--set", invalid)

    def test_role_delivery_permissions(self):
        chart = CHART.parent / "agentgateway"
        for extra, enabled in [
            ([], False),
            (["--set-string", "controller.extraEnv.AGW_ENABLE_TRAFFIC_ROLES=false"], False),
            (["--set-string", "controller.extraEnv.AGW_ENABLE_TRAFFIC_ROLES=true"], True),
            (["--set-string", "controller.extraEnv.AGW_ENABLE_TRAFFIC_ROLES.value=true"], True),
        ]:
            rules = [r for d in render(chart, *extra) if d["kind"] == "ClusterRole"
                     for r in d["rules"] if "enterpriseagentgateway.solo.io" in r["apiGroups"]]
            self.assertEqual(rules, [{
                "apiGroups": ["enterpriseagentgateway.solo.io"],
                "resources": ["enterpriseagentgatewayrolebindings", "enterpriseagentgatewaypolicies", "enterpriseagentgatewaybackends"],
                "verbs": ["list", "watch"],
            }] if enabled else [])

    def test_custom(self):
        config = {"hierarchy": [{"id": k, "expression": "jwt." + k} for k in ("user", "team")],
                  "attributes": [{"id": "costCenter", "displayName": "Cost Center",
                                  "expression": 'coalesce(jwt.costCenter, request.headers["x-cost-center"])'}]}
        values = {"image": "test", "budgetDimensions": {"config": config}}
        actual, = dimensions(render(CHART, values=values))
        self.assertEqual(yaml.safe_load(actual["data"]["dimensions.yaml"]), config)
        for key in ("team", "provider", "model"):
            config["attributes"][0]["id"] = key
            result = subprocess.run(["helm", "template", "test", str(CHART), "-f", "-"],
                                    input=json.dumps(values), text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("budget dimension " + key, result.stderr)

    def test_rls_status_when_native_apis_installed(self):
        chart = CHART.parent / "agentgateway"
        prefix = "enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgateway"
        budget = ["--api-versions", prefix+"Budget"]
        both = budget + ["--api-versions", prefix+"Policy"]
        for args, rls, status in [
            ([], False, False), (budget, False, False), (both, True, True),
            (both + ["--set", "budgets.backend=postgres,database.url.secretName=db,database.url.secretKey=url"], False, True)
        ]:
            docs = render(chart, *args)
            env = [e["value"] for d in docs if d["kind"] == "Deployment"
                   for c in d["spec"]["template"]["spec"]["containers"] for e in c.get("env", [])
                   if e["name"] == "AGW_ENABLE_RLS_BUDGETS"]
            self.assertEqual(env, ["true"] if rls else [])
            writes = [r["verbs"] for d in docs if d["kind"] == "ClusterRole"
                      for r in d["rules"] if "enterpriseagentgatewaybudgets/status" in r.get("resources", [])]
            self.assertEqual(writes, [["update"]] if status else [])

    def test_rate_limit_config_access(self):
        chart = CHART.parent / "agentgateway"
        prefix = "enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgateway"
        native = ["--api-versions", prefix + "Budget", "--api-versions", prefix + "Policy"]
        rate = ["--api-versions", "ratelimit.solo.io/v1alpha1/RateLimitConfig"]
        pg = ["--set", "budgets.backend=postgres,database.url.secretName=db,database.url.secretKey=url"]
        for args, enabled in [(native, False), (rate, False), (native + rate, True), (native + rate + pg, False)]:
            docs = render(chart, *args)
            rules = [r for d in docs if d["kind"] == "ClusterRole"
                     for r in d["rules"] if "ratelimit.solo.io" in r["apiGroups"]]
            self.assertEqual(rules, [{
                "apiGroups": ["ratelimit.solo.io"], "resources": ["ratelimitconfigs"],
                "verbs": ["list", "watch", "create", "update"]
            }] if enabled else [])
            env = [e["value"] for d in docs if d["kind"] == "Deployment"
                   for c in d["spec"]["template"]["spec"]["containers"] for e in c.get("env", [])
                   if e["name"] == "AGW_RATE_LIMIT_API"]
            self.assertEqual(env, ["true"] if enabled else [])

    def test_parameters_discovery(self):
        api = "enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgatewayParameters"
        for args in ([], ["--api-versions", api]):
            docs = render(CHART.parent / "agentgateway", *args)
            rules = [r for d in docs if d["kind"] == "ClusterRole" for r in d.get("rules", [])
                     if "enterpriseagentgatewayparameters" in r.get("resources", [])]
            self.assertEqual(rules, [{"apiGroups": ["enterpriseagentgateway.solo.io"],
                                      "resources": ["enterpriseagentgatewayparameters"],
                                      "verbs": ["list", "watch"]}] if args else [])
            env = [e["value"] for d in docs if d["kind"] == "Deployment"
                   for c in d["spec"]["template"]["spec"]["containers"] for e in c.get("env", [])
                   if e["name"] == "AGW_ENABLE_ENTERPRISE_PARAMETERS"]
            self.assertEqual(env, ["true"] if args else [])

    def test_enterprise_model_discovery(self):
        api = "enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgatewayModel"
        for args in ([], ["--api-versions", api]):
            docs = render(CHART.parent / "agentgateway", *args)
            rights = {name: rule["verbs"] for doc in docs if doc["kind"] == "ClusterRole"
                      for rule in doc.get("rules", []) for name in rule.get("resources", [])
                      if name.startswith("enterpriseagentgatewaymodels")}
            self.assertEqual(rights, {"enterpriseagentgatewaymodels": ["list", "watch"],
                                      "enterpriseagentgatewaymodels/status": ["patch"]} if args else {})
            env = [e["value"] for d in docs if d["kind"] == "Deployment"
                   for c in d["spec"]["template"]["spec"]["containers"] for e in c.get("env", [])
                   if e["name"] == "AGW_ENABLE_ENTERPRISE_MODELS"]
            self.assertEqual(env, ["true"] if args else [])
