import json
from pathlib import Path
import os
import unittest

from verify import compare, first_diff, redact, render, verify


class Contracts(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        root = Path(os.environ["AGW_CONTRACTS"])
        cls.crds = compare(json.loads(p.read_bytes()) for p in (root / "crds").glob("*.json"))

    def test_installed_native_crds(self):
        chart = Path(__file__).resolve().parents[3] / "controller/install/helm/agentgateway-enterprise"
        docs = render(chart, "--include-crds", "--set", "image=test")
        for kind in ["EnterpriseAgentgatewayBudget", "EnterpriseAgentgatewayPolicy",
                     "EnterpriseAgentgatewayRoleBinding", "EnterpriseAgentgatewayParameters",
                     "EnterpriseAgentgatewayModel"]:
            expected = self.crds[kind]
            installed = [d for d in docs if d["kind"] == "CustomResourceDefinition"
                         and d["metadata"]["name"] == expected["metadata"]["name"]]
            self.assertIsNone(first_diff([expected], installed, kind))

    def test_full_chart(self):
        self.assertEqual(17, len(self.crds))
        for kind in ("EnterpriseAgentgatewayExternalSecret", "AgentgatewayParameters",
                     "AuthConfig", "WAFPolicy", "EnterpriseListenerSet"):
            with self.subTest(kind=kind), self.assertRaisesRegex(ValueError, "Missing CRDs.*" + kind):
                compare(obj for name, obj in self.crds.items() if name != kind)
        extra = {"kind": "CustomResourceDefinition", "metadata": {"name": "extras.example.org"},
                 "spec": {"names": {"kind": "Extra"}}}
        with self.assertRaisesRegex(ValueError, "Unexpected CRD: Extra"):
            compare([*self.crds.values(), extra])

    def test_identity(self):
        required = dict(self.crds)
        obj = required.pop("EnterpriseIdentityConfig")
        compare(required.values(), self.crds)
        with self.assertRaisesRegex(ValueError, "Missing CRDs.*EnterpriseIdentityConfig"):
            compare(required.values(), self.crds, identity=True)
        wrong = json.loads(json.dumps(obj))
        wrong["spec"]["names"]["kind"] = "WrongIdentity"
        for identity, candidates in [(False, required), (True, self.crds)]:
            with self.assertRaisesRegex(ValueError, r"EnterpriseIdentityConfig.spec.names.kind"):
                compare([*candidates.values(), wrong], self.crds, identity=identity)
        altered = {**obj, "spec": {**obj["spec"], "scope": "Cluster"}}
        with self.assertRaisesRegex(ValueError, r"EnterpriseIdentityConfig.spec.scope"):
            compare([*required.values(), altered], self.crds)

    def test_drift(self):
        role = self.crds["EnterpriseAgentgatewayRoleBinding"]
        altered = {**role, "spec": {**role["spec"], "scope": "Namespaced"}}
        with self.assertRaisesRegex(ValueError, r"RoleBinding.spec.scope"):
            compare([altered], self.crds)
        with self.assertRaisesRegex(ValueError, "Missing CRDs"):
            compare([role])
        with self.assertRaisesRegex(ValueError, "duplicate"):
            compare([role, role])

    def test_crd_api_version(self):
        for obj in self.crds.values():
            for version in (None, "v1", "apiextensions.k8s.io/v1beta1"):
                candidate = dict(obj, apiVersion=version)
                if version is None:
                    del candidate["apiVersion"]
                with self.assertRaisesRegex(ValueError, r"apiVersion"):
                    compare([candidate], self.crds)

    def test_default_change(self):
        a = {"ui": {"rbac": {"mode": "coarse"}}}
        b = {"ui": {"rbac": {"mode": "fine-grained"}}}
        self.assertEqual(first_diff(a, b, "values"), "values.ui.rbac.mode")
        self.assertEqual(first_diff([False], [0], "flags"), "flags[0]")
        with self.assertRaises(ValueError):
            verify("chart", b"modified", "0" * 64)

    def test_redaction(self):
        secret = {"kind": "Secret", "data": {"a": "original"}, "stringData": {"b": "original"}}
        redact([secret])
        self.assertNotIn("original", json.dumps(secret))
        self.assertEqual(secret["data"], {"a": "[redacted]"})
