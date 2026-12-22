"""Check one Helm render and its backend Secret locally, without echoing input."""
from base64 import b64decode
import sys
from urllib.parse import urlsplit

import yaml


class Invalid(Exception):
    pass


def check(docs, namespace):
    # Match the UI container in the official and compatibility charts.
    candidates = []
    for d in docs:
        if not d or d["kind"] != "Deployment" or d["metadata"].get("namespace", namespace) != namespace:
            continue
        pod = d["spec"]["template"]["spec"]
        for c in pod["containers"]:
            if c["name"] == "ui-backend" or "--ui-dir=/ui" in c.get("args", []):
                candidates.append((pod, c))
    if len(candidates) != 1:
        raise Invalid("Expected one UI deployment in the release namespace.")
    pod, container = candidates[0]
    env = {v["name"]: v.get("value") for v in container.get("env", [])}
    if len(env) != len(container.get("env", [])):
        raise Invalid("Duplicate UI environment entries.")
    if env.get("AUTO_AUTH_ENABLED") == "true":
        raise Invalid("Upstream autoAuth is for evaluation. Configure an external OIDC issuer.")
    issuer = env.get("KAGENT_ENTERPRISE_UI_OIDC_ISSUER")
    if not issuer:
        raise Invalid("No OIDC issuer. The compatibility chart requires ingress authentication and TokenReview.")
    url = urlsplit(issuer)
    if (url.scheme != "https" or not url.hostname or url.username is not None or url.query or url.fragment
            or url.port == 0 or env.get("OIDC_ISSUER") != issuer or any(c.isspace() for c in issuer)):
        raise Invalid("Expected matching HTTPS issuers without credentials, query or fragment.")
    public = env.get("KAGENT_ENTERPRISE_UI_OIDC_UI_CLIENT_ID", "")
    backend = env.get("KAGENT_ENTERPRISE_UI_OIDC_CLIENT_ID", "")
    if (not public.strip() or not backend.strip() or public != env.get("CLIENT_ID")
            or public.strip() == backend.strip() or any("${" in v for v in (public, backend, issuer))):
        raise Invalid("Check the separate public and backend OIDC client IDs and expand placeholders.")
    mount, = (m for m in container["volumeMounts"] if m["mountPath"] == "/usr/share/ui-backend/oidc-secret.txt")
    volume, = (v["secret"] for v in pod["volumes"] if v["name"] == mount["name"])
    secrets = [d for d in docs if d and d["kind"] == "Secret" and d["metadata"]["name"] == volume["secretName"]
               and d["metadata"].get("namespace", namespace) == namespace]
    if len(secrets) != 1 or not mount.get("readOnly") or volume.get("optional"):
        raise Invalid("Supply exactly one matching backend Secret with a required read-only mount.")
    encoded = secrets[0].get("data", {}).get(mount["subPath"], "")
    secret = b64decode(encoded, validate=True).strip()
    if not secret or secret.startswith(b"${") or mount["subPath"] in secrets[0].get("stringData", {}):
        raise Invalid("Missing, ambiguous or empty OIDC backend Secret key.")


def main():
    if len(sys.argv) != 2 or not sys.argv[1]:
        sys.exit("Usage: check_oidc.py RELEASE_NAMESPACE < rendered.yaml")
    try:
        check(list(yaml.safe_load_all(sys.stdin)), sys.argv[1])
    except Invalid as exc:
        sys.exit(str(exc))
    except (yaml.YAMLError, AttributeError, LookupError, TypeError, ValueError):
        # Parser diagnostics can contain rendered credentials.
        sys.exit("Invalid manifests or OIDC Secret mount.")
    print("External OIDC configuration checked offline. Verify discovery and login before rollout.")


if __name__ == "__main__":
    main()
