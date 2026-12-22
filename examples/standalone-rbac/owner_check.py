"""Exercise Standalone UI presets and key ownership with an isolated PostgreSQL store."""

import hashlib
import json
import os
import secrets
import subprocess
from pathlib import Path

from verify import Gateway, KEYS, WAIT, request

OWNER = "agentgateway.dev/owner"


def check(tmp, binary, issuer, jwks, auth, port):
    gateway = Gateway(
        tmp,
        False,
        f"""
config:
  standardAttributes:
    user: 'coalesce(jwt.sub, "unsigned")'
  storage: {{mode: hybrid}}
  database:
    url: "${{DATABASE_URL}}"
rbac:
  mode: fine-grained
  policies:
  - name: operators
    subjects: [{{user: operator}}]
    preset: admin
  - name: developers
    subjects: [{{user: alice}}, {{user: bob}}]
    preset: self-service
  - name: auditors
    subjects: [{{group: auditors}}]
    preset: viewer
gateways:
  management:
    bindAddress: 127.0.0.1
    port: {port}
ui:
  gateways: management
  policies:
    jwtAuth:
      issuer: {issuer}
      audiences: [ui]
      jwks:
        file: {jwks}
llm:
  port: 4000
  discovery: disabled
  policies:
    apiKey:
      mode: strict
      keys:
      - keyHash: sha256:{hashlib.sha256(secrets.token_bytes(32)).hexdigest()}
        metadata: {{name: baseline}}
  models:
  - name: team/fast
    provider: openAI
    params:
      model: gpt-4o-mini
      baseUrl: http://127.0.0.1:1/v1
""",
    )

    def rows(user):
        return request(port, KEYS, **auth(user))["resources"]

    def issue(user, name, status=200, **extra):
        data = {"resources": [{"value": {"metadata": {"name": name, **extra}}}]}
        return request(
            port if user else gateway.admin,
            KEYS + WAIT,
            "PUT",
            data,
            status,
            **(auth(user) if user else {}),
            **{"If-None-Match": "*"},
        )

    with gateway.running(binary):
        caps = request(port, "/api/runtime", **auth("alice"))["ui"]["features"][
            "keyAccess"
        ]
        assert caps["createLlm"] and not caps["viewGlobal"] and not caps["createGlobal"]
        assert not rows("alice")
        assert OWNER not in rows("operator")[0]["value"]["metadata"]
        issue(None, "local")
        assert all(OWNER not in r["value"]["metadata"] for r in rows("operator"))
        issue("auditor", "forbidden", 403)
        issue("alice", "forged", 400, **{OWNER: "bob"})
        created = issue("alice", "client")["resources"][0]
        key = created["value"]["key"]
        assert gateway.models(key) == ["team/fast"]
        assert not rows("bob")
        (row,) = rows("alice")
        assert row["value"]["metadata"][OWNER] == "alice"
        assert "keyHash" in row["value"] and "key" not in row["value"]
        assert row["editable"]
        assert all(not r["editable"] for r in rows("auditor"))
        if os.environ.get("AGW_TEST_BROWSER") == "1":
            subprocess.run(
                ["node", Path(__file__).with_name("owners.cjs")],
                check=True,
                input=json.dumps(
                    {
                        "port": port,
                        "llm": gateway.llm,
                        "headers": {u: auth(u) for u in ("alice", "auditor")},
                    }
                ),
                text=True,
                timeout=75,
            )
            gateway.models(key, 401)
            (row,) = rows("alice")
        path = KEYS + "/" + row["id"] + WAIT
        match = {"If-Match": str(row["revision"])}
        renewed = secrets.token_urlsafe(32)
        update = {
            "value": {
                "metadata": {"name": "client"},
                "keyHash": "sha256:" + hashlib.sha256(renewed.encode()).hexdigest(),
            }
        }
        for other in ("bob", "auditor"):
            request(port, path, "PUT", update, 403, **auth(other), **match)
            request(port, path, "DELETE", None, 403, **auth(other), **match)
        update["value"]["metadata"][OWNER] = "operator"
        request(port, path, "PUT", update, 400, **auth("operator"), **match)
        del update["value"]["metadata"][OWNER]
        request(port, path, "PUT", update, **auth("operator"), **match)
        gateway.models(key, 401)
        assert gateway.models(renewed) == ["team/fast"]
        (current,) = rows("alice")
        assert current["value"]["metadata"][OWNER] == "alice"
        assert "key" not in current["value"]
        own = secrets.token_urlsafe(32)
        update["value"]["keyHash"] = (
            "sha256:" + hashlib.sha256(own.encode()).hexdigest()
        )
        request(
            port,
            path,
            "PUT",
            update,
            **auth("alice"),
            **{"If-Match": str(current["revision"])},
        )
        gateway.models(renewed, 401)
        assert gateway.models(own) == ["team/fast"]
        (current,) = rows("alice")
        assert current["value"]["metadata"][OWNER] == "alice"
        request(
            port,
            path,
            "DELETE",
            None,
            **auth("alice"),
            **{"If-Match": str(current["revision"])},
        )
        gateway.models(own, 401)
        assert not rows("alice")
        print("Standalone ownership, isolated access, rotation and revocation verified")
