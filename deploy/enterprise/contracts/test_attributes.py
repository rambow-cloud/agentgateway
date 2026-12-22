import hashlib
import unittest

from attributes import revision


class AttributeRevision(unittest.TestCase):
    def test_canonical_map(self):
        config = """config:
  standardAttributes:
    user: jwt.sub
    costCenter: 'request.headers["部门$$"]'
"""
        canonical = r'{"costCenter":"request.headers[\"部门$\"]","user":"jwt.sub"}'
        self.assertEqual(revision({"data": {"config.yaml": config}}),
                         hashlib.sha256(canonical.encode()).hexdigest())

    def test_do_not_guess_environment(self):
        for value in ("$USER", "${USER}", "true", "null"):
            config = f"config:\n  standardAttributes:\n    user: {value}"
            with self.assertRaises(ValueError):
                revision({"data": {"config.yaml": config}})
