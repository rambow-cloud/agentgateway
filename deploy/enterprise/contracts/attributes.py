"""Compare a rendered Gateway ConfigMap on stdin with one proxy's applied attributes."""

import argparse
import hashlib
import json
import sys

import yaml


def revision(config_map):
    # The controller escapes dollars before the proxy expands its environment.
    config = yaml.safe_load(config_map["data"]["config.yaml"])
    fields = config["config"]["standardAttributes"]
    if not isinstance(fields, dict):
        raise ValueError

    def expand(text):
        if not isinstance(text, str) or "$" in text.replace("$$", ""):
            raise ValueError
        return text.replace("$$", "$")

    effective = {expand(key): expand(value) for key, value in fields.items()}
    encoded = json.dumps(effective, ensure_ascii=False, sort_keys=True, separators=(",", ":"))
    return hashlib.sha256(encoded.encode()).hexdigest()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--applied", required=True)
    args = parser.parse_args()
    try:
        cm = json.load(sys.stdin)
        version = cm["metadata"]["resourceVersion"]
        if not isinstance(version, str) or not version:
            raise ValueError
        expected = revision(cm)
    except (KeyError, ValueError, TypeError, yaml.YAMLError):
        sys.exit("Expected a rendered Gateway ConfigMap with literal standardAttributes")
    print(f"resourceVersion={json.dumps(version)} expected={expected}")
    if args.applied != expected:
        sys.exit("Proxy revision missing or different")
    print("Proxy revision matches")
