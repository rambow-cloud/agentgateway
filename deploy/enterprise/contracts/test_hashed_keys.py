import json
import unittest

from hashed_keys import LEGACY, ROLE, convert


class HashedKeys(unittest.TestCase):
    def setUp(self):
        self.subject = {"virtualKey": "alice", "user": "alice", "keyHash": "sha256:" + "a" * 64}
        self.binding = {"apiVersion": LEGACY, "kind": ROLE, "metadata": {"namespace": "red"},
                        "spec": {"roles": ["admin"], "subjects": [self.subject]}}

    def test_hash_and_identity_only(self):
        target = convert(self.binding, "legacy", "finance")
        self.assertEqual(target, convert(self.binding, "legacy", "finance"))
        self.assertEqual(target["metadata"]["namespace"], "red")
        self.assertEqual(json.loads(target["data"]["alice"]), {
            "keyHash": self.subject["keyHash"],
            "metadata": {"id": "alice", "user": "alice", "group": "finance"}})
        self.assertNotIn("admin", json.dumps(target))

    def test_ambiguous_or_unmanaged(self):
        for changes in [{"user": ""}, {"key": "raw"}, {"keyHash": "raw"}, {"virtualKey": "self-x"}]:
            self.binding["spec"]["subjects"] = [self.subject | changes]
            self.assertRaises(ValueError, convert, self.binding, "legacy", "finance")
        for changes in [{"virtualKey": "other"}, {"keyHash": "sha256:" + "b" * 64}]:
            self.binding["spec"]["subjects"] = [self.subject, self.subject | changes]
            self.assertRaises(ValueError, convert, self.binding, "legacy", "finance")
        self.binding["spec"]["subjects"] = [self.subject]
        self.binding["metadata"]["annotations"] = {"enterprise.agentgateway.dev/gitops": "true"}
        self.assertRaises(ValueError, convert, self.binding, "legacy", "finance")
