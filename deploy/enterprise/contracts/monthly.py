"""Preview one legacy monthly budget cutover per namespace. Never contacts a cluster."""
import argparse
import json
from pathlib import Path
import re
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

from preflight import PREFIX, inventory
from verify import compare

BUDGET, POLICY, ROLE = (PREFIX + suffix for suffix in ("Budget", "Policy", "RoleBinding"))
DIMENSION = "legacyBudgetUser"
USER = "enterprise.agentgateway.dev/monthly-user"
GROUP = "enterpriseagentgateway.solo.io/v1alpha1"


def valid_name(text):
    return isinstance(text, str) and len(text) <= 63 and re.fullmatch(r"[a-z0-9]([-a-z0-9]*[a-z0-9])?", text)


def entry(spec):
    window, limit = spec["window"], spec["limit"]
    zone = window["timeZone"]
    if (window.get("unit") != "Month" or window.get("alignment") != "Calendar"
            or len(zone) > 64 or not re.fullmatch(r"UTC|[A-Za-z_]+/[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)?", zone)):
        raise ValueError
    ZoneInfo(zone)
    amount, reserve = limit["amount"], spec["reserve"]
    scope = spec.get("scope", "Namespace")
    if (scope not in ("User", "Namespace") or limit["unit"] not in ("USD", "Tokens")
            or type(amount) is not int or type(reserve) is not int or not 1 <= reserve <= amount <= 10**9
            or spec["onBudgetExceeded"] not in ("Block", "Audit")):
        raise ValueError
    item = {"name": "monthly", "limit": limit, "window": window, "onBudgetExceeded": spec["onBudgetExceeded"]}
    if scope == "User":
        item.update(subject={DIMENSION: "*"}, onUnresolvedSubject="Block")
    return item


def externally_managed(meta):
    keys = meta.get("labels", {}).keys() | meta.get("annotations", {}).keys()
    return (meta.get("ownerReferences") or meta.get("labels", {}).get("app.kubernetes.io/managed-by") == "Helm"
            or any(key == "enterprise.agentgateway.dev/gitops" or key.startswith(("argocd.argoproj.io/", "meta.helm.sh/"))
                   or "toolkit.fluxcd.io/" in key for key in keys)
            or any(re.search("argocd|flux|kustomize-controller|helm", field.get("manager", ""), re.I)
                   for field in meta.get("managedFields", [])))


def mapping(source, namespace, policy, personal):
    meta, spec = policy["metadata"], policy["spec"]
    binding = source.get((ROLE, namespace, spec["roleBindingRef"]))
    if not binding or spec["role"] not in binding["spec"]["roles"]:
        raise ValueError
    subjects = binding["spec"]["subjects"]
    if (not subjects or len({s["virtualKey"] for s in subjects}) != len(subjects)
            or len({s["keyHash"] for s in subjects}) != len(subjects)
            or personal and not all(valid_name(s.get("user")) for s in subjects)):
        raise ValueError
    if not any(c.get("type") == "Ready" and c.get("status") == "True" and
               c.get("observedGeneration") == meta["generation"] for c in policy["status"]["conditions"]):
        raise ValueError
    # Rollback compares the exact detached spec, without overwriting later edits.
    detached = {k: v for k, v in spec.items() if k != "budgetRef"}
    uid = {"op": "test", "path": "/metadata/uid", "value": meta["uid"]}
    detach = [uid, {"op": "test", "path": "/metadata/resourceVersion", "value": meta["resourceVersion"]},
              {"op": "remove", "path": "/spec/budgetRef"}]
    restore = [uid, {"op": "test", "path": "/metadata/generation", "value": meta["generation"] + 1},
               {"op": "test", "path": "/spec", "value": detached},
               {"op": "add", "path": "/spec/budgetRef", "value": spec["budgetRef"]}]
    if USER in meta.get("annotations", {}):
        raise ValueError
    if personal:
        path = "/metadata/annotations/" + USER.replace("/", "~1")
        if not meta.get("annotations"):
            detach.append({"op": "add", "path": "/metadata/annotations", "value": {}})
        detach.append({"op": "add", "path": path, "value": "true"})
        restore.extend([{"op": "test", "path": path, "value": "true"}, {"op": "remove", "path": path}])
    return {"route": meta["name"], "binding": spec["roleBindingRef"], "detach": detach, "restore": restore}


def preview(source, target, schemas):
    old, current = inventory(source, schemas, True), inventory(target, schemas, False)
    if any(obj["metadata"].get("deletionTimestamp") for obj in [*old.values(), *current.values()]):
        raise ValueError
    groups = {(ns, name): [] for kind, ns, name in old if kind == BUDGET}
    for (kind, ns, _), obj in old.items():
        if kind == POLICY and "budgetRef" in obj["spec"]:
            groups.setdefault((ns, obj["spec"]["budgetRef"]), []).append(obj)
    # Same discovers every budget in a namespace. Existing selectors in other
    # namespaces can also pick up newly created resources.
    policies = [(ns, obj["spec"]) for (kind, ns, _), obj in current.items() if kind == POLICY]
    used_for_roles = any(DIMENSION in subject.get("dimensions", {}) for (kind, _, _), obj in current.items()
                         if kind == ROLE for subject in obj["spec"]["subjects"])
    batches = []
    for (ns, name), refs in sorted(groups.items()):
        row = {"namespace": ns, "budget": name}
        batches.append(row)
        if not refs or (BUDGET, ns, name) not in old:
            row["blocked"] = "unreferenced budget or missing budgetRef target"
            continue
        spec = old[BUDGET, ns, name]["spec"]
        row["reserveNotMigrated"] = spec.get("reserve")
        try:
            item = entry(spec)
        except (KeyError, TypeError, ValueError, ZoneInfoNotFoundError):
            row["blocked"] = "invalid legacy scope, quota, reserve, action or time zone"
            continue
        if (sum(owner == ns and bool(users) for (owner, _), users in groups.items()) != 1
                or any(owner == ns and kind == BUDGET for kind, owner, _ in current)
                or any(owner == ns or traffic.get("discovery", {}).get("namespaces", {}).get("from", "Same") != "Same"
                       for owner, p in policies if (traffic := p.get("traffic", {}).get("entBudgetEnforcement")) is not None)):
            row["blocked"] = "overlapping budget discovery requires manual isolation"
            continue
        if any(externally_managed(p["metadata"]) for p in refs):
            row["blocked"] = "externally managed policy requires a change at its source"
            continue
        if "subject" in item:
            if used_for_roles:
                row["blocked"] = "legacy budget identity must not grant traffic roles"
                continue
            row["requiredAttribute"] = {"id": DIMENSION, "expression": "apiKey.agwNative.user"}
        try:
            changes = [mapping(old, ns, p, "subject" in item) for p in refs]
        except (KeyError, TypeError, ValueError):
            row["blocked"] = "unready route policy, missing grant, duplicate key or unresolved user"
            continue
        if any((POLICY, ns, p["route"]) in current for p in changes):
            row["blocked"] = "target policy already exists"
            continue

        def resource(kind, key, body):
            return {"apiVersion": GROUP, "kind": kind, "metadata": {"namespace": ns, "name": key}, "spec": body}

        row["changes"] = changes
        row["create"] = [resource(BUDGET, name, {"budgets": [item]})]
        for change in changes:
            route = change["route"]
            row["create"].append(resource(POLICY, route, {
                "targetRefs": [{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "name": route}],
                "traffic": {"entBudgetEnforcement": {"discovery": {"namespaces": {"from": "Same"}}}}}))
    return batches


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for arg in ("contracts", "source", "target"):
        parser.add_argument(arg, type=Path)
    args = parser.parse_args()
    try:
        schemas = compare(json.loads(p.read_bytes()) for p in (args.contracts / "crds").glob("*.json"))
        batches = preview(args.source.read_bytes(), args.target.read_bytes(), schemas)
    except (OSError, ValueError, TypeError, KeyError, AttributeError):
        parser.error("invalid or incomplete inventory or locked CRDs")
    print(json.dumps(batches, indent=2))
    return int(any("blocked" in batch for batch in batches))


if __name__ == "__main__":
    raise SystemExit(main())
