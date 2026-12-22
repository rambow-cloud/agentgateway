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
                "resources": ["enterpriseagentgatewayrolebindings", "enterpriseagentgatewaypolicies"],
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
