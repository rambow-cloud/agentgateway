from copy import deepcopy
import json
import os
from pathlib import Path
import unittest

from monthly import BUDGET, POLICY, ROLE, GROUP, preview
from preflight import LEGACY
from test_preflight import snapshot
from verify import compare


class Monthly(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        root = Path(os.environ["AGW_CONTRACTS"])
        cls.schemas = compare(json.loads(p.read_bytes()) for p in (root / "crds").glob("*.json"))

    def setUp(self):
        def resource(kind, name, **spec):
            return {"apiVersion": LEGACY, "kind": kind, "spec": spec,
                    "metadata": {"name": name, "namespace": "red", "generation": 2,
                                 "uid": "abc", "resourceVersion": "98"}}

        self.budget = resource(BUDGET, "shared", scope="User", reserve=20, onBudgetExceeded="Block",
                               limit={"amount": 120, "unit": "Tokens"},
                               window={"alignment": "Calendar", "unit": "Month", "timeZone": "Asia/Shanghai"})
        self.binding = resource(ROLE, "staff", roles=["developer"], subjects=[
            {"virtualKey": "key1", "keyHash": "private-one", "user": "alice"},
            {"virtualKey": "key2", "keyHash": "private-two", "user": "alice"}])
        self.policy = resource(POLICY, "chat", budgetRef="shared", roleBindingRef="staff", role="developer")
        self.policy["status"] = {"conditions": [{"type": "Ready", "status": "True", "observedGeneration": 2}]}
        self.source = [self.budget, self.binding, self.policy]

    def plan(self, *target):
        result = preview(snapshot(self.source), snapshot(target), self.schemas)
        self.assertNotIn("private-", str(result))
        return result

    def test_user(self):
        other = deepcopy(self.policy)
        other["metadata"]["name"] = "embed"
        self.source.append(other)
        batch, = self.plan()
        self.assertEqual(batch["reserveNotMigrated"], 20)
        budget, chat, embed = batch["create"]
        item, = budget["spec"]["budgets"]
        self.assertEqual(item["subject"], {"legacyBudgetUser": "*"})
        self.assertEqual(item["onUnresolvedSubject"], "Block")
        self.assertEqual(item["window"], self.budget["spec"]["window"])
        self.assertEqual([p["spec"]["targetRefs"][0]["name"] for p in (chat, embed)], ["chat", "embed"])
        for change in batch["changes"]:
            self.assertEqual(change["detach"][1]["value"], "98")
            self.assertEqual(change["restore"][1]["value"], 3)
            self.assertEqual(change["restore"][3]["value"], "shared")

    def test_namespace(self):
        del self.budget["spec"]["scope"]
        self.budget["spec"].update(limit={"unit": "USD", "amount": 40}, onBudgetExceeded="Audit")
        batch, = self.plan()
        entry, = batch["create"][0]["spec"]["budgets"]
        self.assertNotIn("subject", entry)
        self.assertEqual(entry["limit"]["unit"], "USD")
        self.assertEqual(entry["onBudgetExceeded"], "Audit")

    def test_blocked(self):
        for key, value in (("reserve", 121), ("limit", {"amount": 99.9, "unit": "USD"}),
                           ("scope", "Route"), ("window", {"timeZone": "America/Missing",
                                                          "unit": "Month", "alignment": "Calendar"})):
            old = self.budget["spec"][key]
            self.budget["spec"][key] = value
            self.assertNotIn("create", self.plan()[0])
            self.budget["spec"][key] = old
        self.policy["status"]["conditions"][0]["observedGeneration"] = 1
        self.assertNotIn("create", self.plan()[0])
        self.policy["status"]["conditions"][0]["observedGeneration"] = 2
        del self.binding["spec"]["subjects"][1]["user"]
        self.assertNotIn("create", self.plan()[0])
        self.policy["spec"]["budgetRef"] = "broken"
        self.assertTrue(all("blocked" in row for row in self.plan()))

    def test_discovery(self):
        existing = deepcopy(self.policy)
        existing.update(apiVersion=GROUP, spec={"traffic": {"entBudgetEnforcement": {}}})
        self.assertNotIn("create", self.plan(existing)[0])
        existing["metadata"]["namespace"] = "blue"
        self.assertIn("create", self.plan(existing)[0])
        existing["spec"]["traffic"]["entBudgetEnforcement"]["discovery"] = {"namespaces": {"from": "All"}}
        self.assertNotIn("create", self.plan(existing)[0])

    def test_external_owner_and_role_conflicts(self):
        role = {"apiVersion": GROUP, "kind": ROLE, "metadata": {"name": "admins"},
                "spec": {"subjects": [{"dimensions": {"legacyBudgetUser": ["alice"]}}]}}
        self.assertIn("blocked", self.plan(role)[0])
        for key, value in (("ownerReferences", [{"kind": "Parent"}]), ("managedFields", [{"manager": "argocd"}]),
                           ("labels", {"helm.toolkit.fluxcd.io/name": "test"}),
                           ("annotations", {"enterprise.agentgateway.dev/gitops": "true"})):
            self.policy["metadata"][key] = value
            self.assertNotIn("create", self.plan()[0])
            del self.policy["metadata"][key]
