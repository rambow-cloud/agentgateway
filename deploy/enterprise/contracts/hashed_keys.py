"""Convert one verified legacy binding to a new ConfigMap offline. No RBAC is copied."""
import argparse
import json
import re
import sys

from monthly import ROLE, externally_managed, valid_name
from preflight import LEGACY


def convert(binding, name, group):
    meta, subjects = binding["metadata"], binding["spec"]["subjects"]
    namespace = meta["namespace"]
    if (binding["apiVersion"] != LEGACY or binding["kind"] != ROLE
            or not valid_name(namespace) or not valid_name(name)
            or not group.strip() or group.strip() != group
            or externally_managed(meta) or meta.get("deletionTimestamp")
            or not isinstance(subjects, list) or not 1 <= len(subjects) <= 64):
        raise ValueError
    data, seen = {}, set()
    for subject in subjects:
        key, user, digest = subject["virtualKey"], subject["user"], subject["keyHash"]
        if (set(subject) != {"virtualKey", "user", "keyHash"}
                or not valid_name(key) or key.startswith("self-") or not valid_name(user)
                or not re.fullmatch("sha256:[0-9a-f]{64}", digest)
                or key in data or digest in seen):
            raise ValueError
        seen.add(digest)
        data[key] = json.dumps({"keyHash": digest, "metadata": {"id": key, "user": user, "group": group}})
    return {"apiVersion": "v1", "kind": "ConfigMap", "data": data,
            "metadata": {"name": name, "namespace": namespace,
                         "labels": {"agentgateway.solo.io/virtual-key-set": name}}}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--name", required=True)
    parser.add_argument("--group", required=True, help="Verified common group for every subject")
    args = parser.parse_args()
    try:
        json.dump(convert(json.load(sys.stdin), args.name, args.group), sys.stdout)
    except (KeyError, ValueError, TypeError, AttributeError):
        parser.error("Cannot convert this binding. Check ownership, identities and hashes or reissue keys.")
