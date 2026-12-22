"""Materialize a verified, offline reference bundle. Never contact a cluster."""
import argparse
import hashlib
import json
from pathlib import Path
import subprocess
import tarfile
import tempfile
import urllib.request

import yaml

HERE = Path(__file__).resolve().parent
LOCK = json.loads((HERE / "lock.json").read_text())
CHART = "enterprise-agentgateway"
REGISTRY = "oci://us-docker.pkg.dev/solo-public/enterprise-agentgateway/charts"
SCHEMA = "https://docs.solo.io/agentgateway/standalone/latest/reference/configuration/config.json"


def verify(name, data, expected):
    actual = hashlib.sha256(data).hexdigest()
    if actual != expected:
        raise ValueError(f"{name}: expected {expected}, got {actual}")


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode()


def documents(raw):
    return [obj for obj in yaml.load_all(raw, Loader=yaml.CSafeLoader) if obj]


def compare(objects, reference=None, *, identity=False):
    specs = LOCK["spec"] | LOCK["optionalSpec"]
    names = {crd["metadata"]["name"]: kind for kind, crd in (reference or {}).items()}
    found = {}
    for obj in objects:
        if obj["kind"] != "CustomResourceDefinition":
            continue
        spec = obj["spec"]
        kind = spec["names"]["kind"]
        expected = names.get(obj["metadata"]["name"])
        if expected and kind != expected:
            raise ValueError(f"{expected}.spec.names.kind: got {kind}")
        if kind not in specs:
            raise ValueError(f"Unexpected CRD: {kind}")
        if obj.get("apiVersion") != "apiextensions.k8s.io/v1":
            raise ValueError(f"{kind}.apiVersion must be apiextensions.k8s.io/v1")
        if kind in found or obj["metadata"]["name"] != spec["names"]["plural"] + "." + spec["group"]:
            raise ValueError(f"{kind}: duplicate or invalid CRD name")
        if reference:
            diff = first_diff(reference[kind]["spec"], spec, kind + ".spec")
            if diff:
                raise ValueError(f"CRD mismatch at {diff}")
        verify(kind, canonical(spec), specs[kind])
        found[kind] = obj
    missing = (specs if identity else LOCK["spec"]).keys() - found.keys()
    if missing:
        raise ValueError(f"Missing CRDs: {sorted(missing)}")
    return found


def first_diff(a, b, path):
    if type(a) is not type(b):
        return path
    if isinstance(a, dict):
        for key in sorted(a.keys() | b.keys()):
            field = path + "." + key
            if key not in a or key not in b:
                return field
            diff = first_diff(a[key], b[key], field)
            if diff:
                return diff
    elif isinstance(a, list):
        if len(a) != len(b):
            return path
        for i, (left, right) in enumerate(zip(a, b)):
            diff = first_diff(left, right, f"{path}[{i}]")
            if diff:
                return diff
    elif a != b:
        return path


def render(chart, *options, values=None):
    cmd = ["helm", "template", CHART, str(chart), "--namespace", "agentgateway-system", *options]
    if values is not None:
        cmd.extend(["-f", "-"])
    return documents(subprocess.check_output(cmd, input=canonical(values) if values else None))


def build(root, cache):
    schema = cache / "config.json"
    if not schema.exists():
        with urllib.request.urlopen(SCHEMA, timeout=30) as response:
            data = response.read()
        verify(SCHEMA, data, LOCK["config.json"])
        schema.write_bytes(data)
    data = schema.read_bytes()
    verify(schema, data, LOCK["config.json"])
    (root / schema.name).write_bytes(data)

    charts = {}
    for name, digest in LOCK["charts"].items():
        version = LOCK["version"]
        path = cache / f"{name}-{version}.tgz"
        if not path.exists():
            subprocess.run(["helm", "pull", f"{REGISTRY}/{name}", "--version", version,
                            "--destination", str(cache)], check=True)
        verify(path, path.read_bytes(), digest)
        charts[name] = path
        with tarfile.open(path) as archive:
            for member in archive:
                if member.name in (f"{name}/values.yaml", f"{name}/charts/{CHART}-ui/values.yaml"):
                    dest = root / member.name
                    dest.parent.mkdir(parents=True, exist_ok=True)
                    dest.write_bytes(archive.extractfile(member).read())

    chart = charts[CHART + "-crds"]
    if compare(render(chart)).keys() & LOCK["optionalSpec"].keys():
        raise ValueError("Identity CRD must be opt-in")
    crds = compare(render(chart, "--set", "installIdentityConfigCRD=true"), identity=True)
    (root / "crds").mkdir()
    for kind, obj in crds.items():
        (root / "crds" / (kind + ".json")).write_bytes(canonical(obj))

    external = ["--set", "licensing.createSecret=false"]
    standalone = charts[CHART + "-standalone"]
    cases = {
        "kubernetes": render(charts[CHART], *external),
        "kubernetes-autoauth": render(charts[CHART], *external, "--set", "ui.enabled=true"),
        "kubernetes-rls": render(charts[CHART], *external, "-f", str(HERE / "rls.yaml")),
        "kubernetes-oidc": render(charts[CHART], *external, "-f", str(HERE / "oidc.yaml"),
                                  "-f", str(HERE / "postgres.yaml"), "--set", "ui.features.costManagement=true"),
        "standalone": render(standalone),
        "standalone-oidc": render(standalone, values={"config": yaml.safe_load((HERE / "standalone.yaml").read_bytes())}),
    }
    for name, docs in cases.items():
        redact(docs)
        (root / (name + ".json")).write_text(json.dumps(docs, indent=2, ensure_ascii=False))
    return cases, crds


def redact(docs):
    for obj in docs:
        if obj["kind"] == "Secret":
            for key in ("data", "stringData"):
                if key in obj:
                    obj[key] = dict.fromkeys(obj[key], "[redacted]")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path, help="new directory for the reference bundle")
    parser.add_argument("--cache", type=Path, required=True, help="download cache")
    parser.add_argument("--compare", type=Path, help="rendered candidate CRDs (multi-document YAML)")
    parser.add_argument("--identity", action="store_true", help="require Identity CRD in --compare")
    parser.add_argument("--render", nargs=2, metavar=("CASE", "FILE"),
                        help="compare an equivalent Helm render with a pinned case")
    args = parser.parse_args()
    if args.identity and not args.compare:
        parser.error("--identity requires --compare")
    if args.output.exists():
        parser.error("choose a new output directory")
    args.cache.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=args.output.parent) as tmp:
        root = Path(tmp)
        cases, crds = build(root, args.cache)
        for name, docs in cases.items():
            verify(name, canonical(docs), LOCK["render"][name])
        if args.render:
            name, path = args.render
            candidate = documents(Path(path).read_bytes())
            redact(candidate)
            diff = first_diff(cases[name], candidate, name)
            if diff:
                raise ValueError(f"{path}: render mismatch at {diff}")
        if args.compare:
            compare(documents(args.compare.read_bytes()), crds, identity=args.identity)
        root.rename(args.output)
    print(f"{LOCK['version']}: verified {len(cases)} renders and {len(crds)} reference CRDs")
    if args.compare:
        print(f"Matched {args.compare}")


if __name__ == "__main__":
    main()
