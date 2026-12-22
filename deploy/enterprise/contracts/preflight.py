"""Read-only enterprise migration inventory. Accept kubectl JSON snapshots only."""
import argparse
from collections import Counter
from hashlib import sha256
import json
from pathlib import Path

from verify import canonical, compare

LEGACY = "enterprise.agentgateway.dev/v1alpha1"
PREFIX = "EnterpriseAgentgateway"
GAPS = {
    "Budget": ["spec.reserve", "spec.scope", "spec.limit/window -> spec.budgets[]"],
    "RoleBinding": ["spec.subjects[].keyHash cannot restore a credential",
                    "spec.subjects[].virtualKey/user -> dimensions", "namespaced -> cluster"],
    "RBACPolicy": ["spec.subjects -> principals", "spec.grants[].verbs and SAR cannot preserve accessLevel"],
    "Policy": ["spec.role/roleBindingRef/budgetRef -> targetRefs and traffic policies"],
}


def inventory(data, schemas, source):
    doc = json.loads(data)
    if doc["kind"] != "List" or doc["apiVersion"] != "v1" or not isinstance(doc["items"], list):
        raise ValueError("expected kubectl -o json List")
    if doc["metadata"].get("continue"):
        raise ValueError("incomplete snapshot")
    index = {}
    for obj in doc["items"]:
        kind, meta = obj["kind"], obj["metadata"]
        schema = schemas[kind]["spec"]
        version = LEGACY if source else schema["group"] + "/v1alpha1"
        ns = meta.get("namespace", "")
        if ns is None:
            ns = ""
        if (obj["apiVersion"] != version or not isinstance(meta["name"], str) or not meta["name"]
                or not isinstance(ns, str)
                or bool(ns) != (source or schema["scope"] == "Namespaced")):
            raise ValueError("unexpected GVK or scope")
        key = kind, ns, meta["name"]
        if key in index:
            raise ValueError("duplicate object")
        index[key] = obj
    return index


def report(source, target, schemas):
    old = inventory(source, schemas, True)
    existing = inventory(target, schemas, False)
    destinations = {
        (kind, ns, name): (kind, ns if schemas[kind]["spec"]["scope"] == "Namespaced" else "", name)
        for kind, ns, name in old
    }
    counts = Counter(destinations.values())
    rows = []
    for key, dest in sorted(destinations.items()):
        kind, ns, name = key
        obj = old[key]
        meta, spec = obj["metadata"], obj["spec"]
        schema = schemas[kind]["spec"]
        gaps = GAPS[kind.removeprefix(PREFIX)].copy()
        if dest in existing:
            gaps.append("target already exists")
        if counts[dest] > 1:
            gaps.append("multiple sources share target")
        refs = []
        for field, suffix in (("budgetRef", "Budget"), ("roleBindingRef", "RoleBinding")):
            if field in spec:
                ref = PREFIX + suffix, ns, spec[field]
                refs.append({"field": field, "source": ref, "target": destinations.get(ref)})
                if ref not in old:
                    gaps.append("unresolved " + field)
        if kind == PREFIX + "Policy":
            route = ("HTTPRoute", ns, name)
            refs.append({"field": "implicit gateway.networking.k8s.io target", "source": route, "target": route})
        rows.append({
            "source": {"apiVersion": LEGACY, "kind": kind, "namespace": ns, "name": name,
                       "uid": meta.get("uid"), "resourceVersion": meta.get("resourceVersion"),
                       "sha256": sha256(canonical(obj)).hexdigest()},
            "managedBy": meta.get("labels", {}).get("app.kubernetes.io/managed-by"),
            "owners": meta.get("ownerReferences", []),
            "target": {"apiVersion": schema["group"] + "/v1alpha1", "kind": kind,
                       "namespace": dest[1] or None, "name": name, "scope": schema["scope"]},
            "references": refs, "conflicts": gaps,
        })
    return {"sourceSha256": sha256(source).hexdigest(), "targetSha256": sha256(target).hexdigest(),
            "order": ["verify backups and ownership", "resolve conflicts and provision credentials",
                      "validate RBACPolicy, RoleBinding and Budget", "validate Policy references",
                      "compare access and usage before cutover"],
            "blocked": bool(rows), "objects": rows}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("contracts", type=Path)
    parser.add_argument("source", type=Path)
    parser.add_argument("target", type=Path)
    args = parser.parse_args()
    try:
        schemas = compare(json.loads(p.read_bytes()) for p in (args.contracts / "crds").glob("*.json"))
        output = report(args.source.read_bytes(), args.target.read_bytes(), schemas)
    except (OSError, ValueError, TypeError, KeyError, AttributeError):
        parser.error("invalid snapshot or contract bundle; verify both complete lists and locked CRDs")
    print(json.dumps(output, indent=2))
    return int(output["blocked"])


if __name__ == "__main__":
    raise SystemExit(main())
