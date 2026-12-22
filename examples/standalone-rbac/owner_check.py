"""Exercise Standalone UI presets and key ownership with an isolated PostgreSQL store."""

import hashlib
import json
import os
import secrets
import subprocess
import threading
from http.server import ThreadingHTTPServer
from pathlib import Path

from usage_check import Model
from verify import KEYS, WAIT, Gateway, eventually, request

OWNER = "agentgateway.dev/owner"


def check(tmp, binary, issuer, jwks, auth, port):
    with ThreadingHTTPServer(("127.0.0.1", 0), Model) as service:
        Model.pause.set()
        threading.Thread(target=service.serve_forever, daemon=True).start()
        try:
            exercise(tmp, binary, issuer, jwks, auth, port, service.server_port)
        finally:
            service.shutdown()


def exercise(tmp, binary, issuer, jwks, auth, port, model_port):
    gateway = Gateway(
        tmp,
        False,
        f"""
config:
  standardAttributes:
    user: 'coalesce(apiKey["agentgateway.dev/owner"], jwt.sub, "unsigned")'
    group: 'coalesce(jwt.groups, "developers")'
  logging:
    database:
      enabled: true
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
  - name: tracing
    subjects: [{{user: logreader}}]
    grants: [{{resource: logs, access: view}}]
  - name: statistics
    subjects: [{{user: analyst}}]
    grants: [{{resource: analytics, access: view}}]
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
      baseUrl: http://127.0.0.1:{model_port}/v1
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
        request(port, path, "DELETE", None, 412, **auth("alice"), **{"If-Match": str(current["revision"])})
        gateway.models(renewed, 401)
        assert gateway.models(own) == ["team/fast"]
        second = issue("bob", "separate")["resources"][0]["value"]["key"]
        for credential in (own, second, second):
            request(
                gateway.llm,
                "/v1/chat/completions",
                "POST",
                {
                    "model": "team/fast",
                    "messages": [{"role": "user", "content": "test"}],
                },
                Authorization="Bearer " + credential,
            )

        def logs(user, action="search", **payload):
            return request(port, "/api/logs/" + action, "POST", payload, **auth(user))

        def calls(user):
            result = logs(
                user,
                includeAttributes=True,
                filters={"attributes": {"agentgateway.user": "bob"}},
            )
            return [r for r in result["logs"] if r["usage"]["totalTokens"] == 10]

        eventually(lambda: len(calls("bob")) == 2 and len(calls("alice")) == 1)
        [alice] = calls("alice")
        bob = calls("bob")[0]
        assert alice["attributes"]["agentgateway.user"] == "alice"
        assert logs("alice", "get", id=bob["id"], includePayload=True)["log"] is None
        assert logs("alice", "get", id=alice["id"])["log"]["id"] == alice["id"]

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
        request(port, path, "DELETE", None, 404, **auth("alice"), **{"If-Match": str(current["revision"])})
        assert not rows("alice")
        gateway.models(own, 401)
        assert gateway.models(second) == ["team/fast"]
        assert not rows("alice")
        assert calls("alice")[0]["id"] == alice["id"]
        for u, expected, key_name in (("alice", 10, "client"), ("bob", 20, "separate")):
            summary = logs(
                u,
                "analytics/summary",
                filters={"attributes": {"agentgateway.user": ["bob", "alice"]}},
                groupBy=[{"field": "attributes", "key": "agw.api_key.name"}],
            )
            assert sum(g["totalTokens"] for g in summary["groups"]) == expected
            assert summary["filterOptions"]["agentgateway.user"] == [u]
            assert summary["filterOptions"]["agw.api_key.name"] == [key_name]
            assert (
                sum(
                    g["totalTokens"]
                    for g in summary["buckets"]
                    if g["group"].get("agw.api_key.name") == key_name
                )
                == expected
            )
        assert set(
            logs("operator", "analytics/summary")["filterOptions"]["agentgateway.user"]
        ) >= {"alice", "bob"}
        if os.environ.get("AGW_TEST_BROWSER") == "1":
            subprocess.run(
                ["node", Path(__file__).with_name("analytics.cjs")],
                check=True,
                input=json.dumps(
                    {
                        "port": port,
                        "headers": {
                            u: auth(u) for u in ("alice", "bob", "logreader", "analyst")
                        },
                    }
                ),
                text=True,
                timeout=90,
            )
        print(
            "Scoped log search, payload lookup, historical usage and analytics options verified"
        )
        print("Standalone ownership, isolated access, rotation and revocation verified")
