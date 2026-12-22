import json
import os
from pathlib import Path
import unittest

from preflight import LEGACY, PREFIX, report
from verify import canonical, compare, documents


def snapshot(items):
    return canonical({"apiVersion": "v1", "kind": "List", "metadata": {}, "items": items})


class Preflight(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        root = Path(os.environ["AGW_CONTRACTS"])
        cls.schemas = compare(json.loads(p.read_bytes()) for p in (root / "crds").glob("*.json"))

    def test_collision_and_references(self):
        sample = Path(__file__).resolve().parents[3] / "examples/kubernetes-enterprise/resources.yaml"
        old = []
        for ns in ("red", "blue"):
            for obj in documents(sample.read_bytes()):
                if obj["apiVersion"] == LEGACY:
                    obj["metadata"].update(namespace=ns, labels={"app.kubernetes.io/managed-by": "helm"})
                    old.append(obj)
        data = snapshot(old)
        target = snapshot([{"apiVersion": "enterpriseagentgateway.solo.io/v1alpha1", "kind": PREFIX + "Budget",
                            "metadata": {"namespace": "red", "name": "monthly"}}])
        result = report(data, target, self.schemas)
        self.assertTrue(result["blocked"])
        self.assertNotIn("sha256:0000", str(result))
        self.assertEqual(len(result["objects"]), 8)
        for row in result["objects"]:
            ns = row["source"]["namespace"]
            self.assertEqual(row["managedBy"], "helm")
            if row["target"]["kind"] == PREFIX + "RoleBinding":
                self.assertIn("multiple sources share target", row["conflicts"])
                self.assertIsNone(row["target"]["namespace"])
            elif row["target"]["kind"] == PREFIX + "Policy":
                self.assertEqual([ref["source"][1] for ref in row["references"]], [ns, ns, ns])
                self.assertEqual([ref["target"][1] for ref in row["references"]], [ns, "", ns])
                self.assertEqual(row["references"][-1]["source"], ("HTTPRoute", ns, "chat"))
            else:
                self.assertEqual(row["target"]["namespace"], ns)
                self.assertEqual("target already exists" in row["conflicts"],
                                 ns == "red" and row["target"]["kind"] == PREFIX + "Budget")
        self.assertEqual(data, snapshot(old))

    def test_existing_cluster_binding(self):
        obj = {"apiVersion": LEGACY, "kind": PREFIX + "RoleBinding", "spec": {},
               "metadata": {"namespace": "red", "name": "staff"}}
        for ns in ({}, {"namespace": None}, {"namespace": ""}):
            target = dict(obj, apiVersion="enterpriseagentgateway.solo.io/v1alpha1",
                          metadata={"name": "staff", **ns})
            row = report(snapshot([obj]), snapshot([target]), self.schemas)["objects"][0]
            self.assertIn("target already exists", row["conflicts"])
        for ns in (False, 0, "red"):
            target["metadata"]["namespace"] = ns
            with self.assertRaises(ValueError):
                report(snapshot([obj]), snapshot([target]), self.schemas)

    def test_invalid_or_missing(self):
        item = {"apiVersion": LEGACY, "kind": PREFIX + "Policy", "metadata": {"name": "x", "namespace": "red"},
                "spec": {"budgetRef": "not-found"}}
        result = report(snapshot([item]), snapshot([]), self.schemas)
        self.assertIn("unresolved budgetRef", result["objects"][0]["conflicts"])
        for bad in (snapshot([item, item]), snapshot([dict(item, apiVersion="bogus")]), b'{"kind":"Secret"}'):
            with self.assertRaises(ValueError):
                report(bad, snapshot([]), self.schemas)
        self.assertFalse(report(snapshot([]), snapshot([]), self.schemas)["blocked"])
