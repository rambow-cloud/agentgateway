"""Verify Standalone RBAC with two real processes, a disposable database and short-lived test JWTs."""

import base64
import json
import os
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path

from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import padding, rsa

# Share the two-replica harness with the fixed-policy example.
sys.path.insert(
    0, str(Path(__file__).resolve().parents[1] / "llm-tenancy" / "postgres")
)
from verify import KEYS, WAIT, Gateway, eventually, request


def b64(x):
    if isinstance(x, int):
        x = x.to_bytes((x.bit_length() + 7) // 8, "big")
    if not isinstance(x, bytes):
        x = json.dumps(x).encode()
    return base64.urlsafe_b64encode(x).rstrip(b"=").decode()


private = rsa.generate_private_key(65537, 2048)
pub = private.public_key().public_numbers()
issuer = "https://id.example.com"


def token(user):
    body = (
        b64({"kid": "test", "alg": "RS256"})
        + "."
        + b64({"iss": issuer, "sub": user, "aud": "ui", "exp": int(time.time() + 1200)})
    )
    return (
        body
        + "."
        + b64(private.sign(body.encode(), padding.PKCS1v15(), hashes.SHA256()))
    )


def auth(user):
    return {"Authorization": "Bearer " + token(user)}


binary = os.environ.get("AGENTGATEWAY_BIN", "target/debug/agentgateway")
endpoint = "/api/config/access"


def main():
    if not os.environ.get("AGW_TEST_TENANT_DATABASE_URL", "").startswith(
        ("postgres://", "postgresql://")
    ):
        raise SystemExit(
            "Set AGW_TEST_TENANT_DATABASE_URL to a disposable PostgreSQL database"
        )
    with tempfile.TemporaryDirectory() as tmp:
        verify(tmp)


def verify(tmp):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    jwks = Path(tmp) / "jwks"
    jwks.write_text(
        json.dumps(
            {
                "keys": [
                    {
                        "kid": "test",
                        "use": "sig",
                        "kty": "RSA",
                        "alg": "RS256",
                        "n": b64(pub.n),
                        "e": b64(pub.e),
                    }
                ]
            }
        )
    )
    base = Path(__file__).with_name("config.yaml").read_text()
    # Keep even a mistakenly allowed test call off the provider network.
    base = base.replace('apiKey: "${OPENAI_API_KEY}"', "baseUrl: http://127.0.0.1:1/v1")
    management = (
        base
        + f"""
gateways:
  management:
    port: {port}
ui:
  gateways: management
  policies:
    jwtAuth:
      issuer: {issuer}
      audiences: [ui]
      jwks:
        file: {jwks}
"""
    )
    w = Gateway(tmp, False, management)
    r = Gateway(tmp, True, base)
    w.env["UI_FILE_READ_ONLY"] = "false"  # RBAC itself must protect the baseline.

    def get(user="platform-admin"):
        return request(port, endpoint, **auth(user))

    def write(action, user="platform-admin", status=200, stale=False, **args):
        rev = get(user)["generation"]
        return request(
            port,
            endpoint + WAIT,
            "PUT",
            dict(action=action, **args),
            status,
            **auth(user),
            **{"If-Match": str(rev - int(stale))},
        )

    with w.running(binary), r.running(binary):
        print("Both replicas started")
        assert request(w.admin, "/api/runtime")["ui"]["access"]["platformAdmin"]
        assert not request(port, "/api/runtime", **auth("dev"))["ui"]["access"][
            "platformAdmin"
        ]
        assert (
            not get()["users"]
            and not get()["organizations"]
            and not request(w.admin, "/api/config/resources/llm.apiKey")["resources"]
        ), "Use a fresh database"
        request(w.admin, "/api/config/resources/rbac.directory", status=400)
        request(w.admin, "/api/config/raw", "POST", "{}", status=403)
        for path in [
            "/api/config/raw",
            "/api/config",
            "/api/config/resources",
            "/api/logs/search",
        ]:
            request(
                port,
                path,
                "POST" if "logs" in path else "GET",
                status=403,
                **auth("dev"),
            )
        request(port, endpoint, status=403, **{"x-user": "platform-admin"})
        request(
            port,
            endpoint,
            "PUT",
            {"action": "removeUser", "id": "missing"},
            412,
            **auth("platform-admin"),
        )
        for u in ["owner", "manager", "dev", "reader", "other"]:
            write("saveUser", value={"id": u, "name": u})
        before = get()["generation"]
        request(
            port,
            endpoint,
            "PUT",
            {"action": "saveUser", "value": {"id": "other", "name": "wrong-session"}},
            412,
            **auth("platform-admin"),
            **{
                "If-Match": str(before),
                "X-Agentgateway-Expected-Subject": "%22alice%22",
            },
        )
        assert get()["generation"] == before
        unchanged = write("saveUser", value={"id": "other", "name": "other"})
        assert (
            unchanged["generation"] == before == get()["generation"] == w.generation()
        )
        eventually(lambda: r.generation() == before)
        print(
            "Identical save preserved the applied generation on both replicas",
            flush=True,
        )
        write("removeUser", id="other", stale=True, status=412)
        write("removeUser", id="other", user="owner", status=403)
        for org in ["a", "b"]:
            write(
                "saveOrganization",
                value={
                    "id": org,
                    "name": org,
                    "admins": ["owner"] if org == "a" else [],
                    "members": ["manager", "dev", "reader"]
                    if org == "a"
                    else ["other", "dev"],
                    "allowedModels": ["team/*"],
                },
            )
            write(
                "saveWorkspace",
                user="owner" if org == "a" else "platform-admin",
                value={
                    "id": "same",
                    "organization": org,
                    "name": "same",
                    "allowedModels": ["team/fast"],
                },
            )

        def scope(u, org="a"):
            return {"organization": org, "workspace": "same", "user": u}

        def bind(
            u, role, org="a", by="owner", status=200, models=("team/fast", "team/large")
        ):
            write(
                "saveBinding",
                user=by,
                status=status,
                value={"scope": scope(u, org), "role": role, "allowedModels": models},
            )

        bind("owner", "developer", status=403)
        bind("owner", "developer", by="platform-admin")
        assert scope("owner") not in get("owner")["permissions"]["editBindings"]
        bind("owner", "workspaceAdmin", status=403)
        write(
            "saveWorkspace",
            user="owner",
            status=403,
            value={
                "id": "same",
                "organization": "a",
                "name": "same",
                "allowedModels": ["team/*"],
            },
        )
        write("removeBinding", scope=scope("owner"))
        bind("manager", "workspaceAdmin")
        bind("dev", "developer", by="manager")
        bind("reader", "viewer", by="manager", models=[])
        bind("dev", "developer", "b", by="platform-admin")
        bind("dev", "workspaceAdmin", by="manager", status=403)
        bind("manager", "developer", by="manager", status=403)
        bind("dev", "viewer", "b", by="owner", status=403)
        assert len(get("dev")["workspaces"]) == 2
        assert len(get("manager")["workspaces"]) == 1
        assert not get("unassigned")["users"]
        assert get("dev")["permissions"]["manageMembers"] == []
        assert len(get("dev")["permissions"]["issueKeys"]) == 2
        print("roles and isolation verified", flush=True)
        write("issueKey", user="reader", scope=scope("reader"), name="fail", status=403)
        write("issueKey", user="manager", scope=scope("dev"), name="fail", status=403)
        # The platform's general key editor must enforce the same immutable scope
        # and owner as the dedicated self-service API.
        resource = request(
            port,
            KEYS + WAIT,
            "PUT",
            {
                "resources": [
                    {
                        "value": {
                            "scope": scope("dev"),
                            "metadata": {"name": "delegated"},
                        }
                    }
                ]
            },
            **auth("platform-admin"),
        )["resources"][0]
        assert resource["value"]["metadata"]["agentgateway.dev/owner"] == "dev"
        # Both resource views must project the same tenant hierarchy without
        # exposing internal directory rows. Only the unfiltered view includes keys.
        all_rows = request(w.admin, "/api/config/resources")["resources"]
        policies = request(w.admin, "/api/config/resources/llm.policy")["resources"]
        assert all(row["kind"] == "llm.policy" for row in policies)
        assert all(row["kind"] != "rbac.directory" for row in all_rows)
        assert [row for row in all_rows if row["kind"] == "llm.policy"] == policies
        (tenancy,) = [row["value"] for row in policies if row["id"] == "tenancy"]
        projected = {
            (org["id"], workspace["id"], user["id"])
            for org in tenancy["organizations"]
            for workspace in org["workspaces"]
            for user in workspace["users"]
        }
        assert projected == {
            ("a", "same", "manager"),
            ("a", "same", "reader"),
            ("a", "same", "dev"),
            ("b", "same", "dev"),
        }
        assert any(
            row["kind"] == "llm.apiKey" and row["id"] == resource["id"]
            for row in all_rows
        )
        print("Directory and key resource views verified", flush=True)
        path = KEYS + "/" + resource["id"]
        revision = {"If-Match": str(resource["revision"])}
        for changed in [scope("reader"), scope("dev", "b")]:
            request(
                port,
                path + WAIT,
                "PUT",
                {"value": {"scope": changed}},
                409,
                **auth("platform-admin"),
                **revision,
            )
        assert w.models(resource["value"]["key"]) == ["team/fast"]
        assert get("dev")["keys"][0]["scope"] == scope("dev")
        write("revokeKey", user="dev", id=resource["id"])
        print("Owner and immutable key scope verified", flush=True)
        result = write("issueKey", user="dev", scope=scope("dev"), name="demo")
        key = result["key"]
        assert key and key not in str(get("dev")) and not get("other")["keys"]
        kid = get("dev")["keys"][0]["id"]
        write("revokeKey", user="other", id=kid, status=403)
        eventually(lambda: r.generation() == result["generation"])
        assert r.models(key) == w.models(key) == ["team/fast"]
        for gateway in [w, r]:
            request(
                gateway.llm,
                "/v1/chat/completions",
                "POST",
                {
                    "model": "team/large",
                    "messages": [{"role": "user", "content": "test"}],
                },
                403,
                Authorization=f"Bearer {key}",
            )
        print("filtered models on both replicas", flush=True)
        write("removeBinding", user="owner", scope=scope("dev"), status=422)
        bind("dev", "viewer", models=[])
        write("issueKey", user="dev", scope=scope("dev"), name="fail", status=403)
        assert w.models(key) == []
        eventually(lambda: r.generation() == w.generation())
        assert r.models(key) == []
        request(r.admin, endpoint, "PUT", {"action": "removeUser", "id": "dev"}, 403)
        assert w.file.read_text() == w.baseline
    with w.running(binary):
        assert get("dev")["keys"] == []
        assert [k["id"] for k in get("owner")["keys"]] == [kid]
        assert w.models(key) == []
        write("revokeKey", user="owner", id=kid)
        w.models(key, 401)
        write("removeBinding", user="owner", scope=scope("dev"))
        assert len(get("dev")["workspaces"]) == 1
        print("restart and revocation verified")

    # Check file-owned keys both offline and with a real database membership.
    for entry, valid in [
        ("{key: local-test-only}", False),
        (
            "{key: local-test-only, scope: {organization: b, workspace: same, user: dev}}",
            True,
        ),
    ]:
        w.file.write_text(w.baseline.replace("keys: []", f"keys: [{entry}]"))
        check = subprocess.run(
            [binary, "-f", str(w.file), "--validate-only"],
            env=w.env,
            check=False,
            capture_output=True,
            timeout=15,
        )
        assert (check.returncode == 0) == valid
        if valid:
            with w.running(binary):
                assert w.models("local-test-only") == ["team/fast"]
    print("File key scope checked offline and resolved on startup")

    # Keep the identity listener and directory but run without the LLM surface.
    w.file.write_text(base.split("\nllm:", 1)[0] + management[len(base) :])
    with w.running(binary):
        assert len(get("dev")["bindings"]) == 1
        assert get("dev")["permissions"]["issueKeys"] == []
        write(
            "issueKey", user="dev", scope=scope("dev", "b"), name="disabled", status=403
        )
        print("No personal key issuance without an LLM router")


if __name__ == "__main__":
    main()
