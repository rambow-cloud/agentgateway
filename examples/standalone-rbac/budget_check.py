"""Verify scoped Standalone usage with real JWTs, PostgreSQL and an isolated model."""

import json
import os
import subprocess
import threading
from http.server import ThreadingHTTPServer
from pathlib import Path

from usage_check import Model
from verify import Gateway, eventually, request

BUDGETS = "/api/config/resources/llm.budget"
RESET = "/api/budgets/reset"


def check(tmp, binary, issuer, jwks, auth, port):
    service = ThreadingHTTPServer(("127.0.0.1", 0), Model)
    Model.pause.set()
    threading.Thread(target=service.serve_forever, daemon=True).start()
    gateway = Gateway(
        tmp,
        False,
        f"""
config:
  standardAttributes:
    user: 'coalesce(jwt.sub, "alice")'
    group: 'coalesce(jwt.groups, "auditors")'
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
    subjects: [{{user: alice}}]
    preset: self-service
  - name: readers
    subjects: [{{user: reader}}]
    preset: viewer
  - name: scoped
    subjects: [{{user: auditor}}]
    grants: [{{resource: llm.budget, access: manage, scope: {{owner: self}}}}]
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
  budgets:
  - name: personal
    subject: {{user: alice}}
    limit: {{amount: 100, unit: Tokens}}
    onBudgetExceeded: Audit
  - name: models
    subject: {{model: "*"}}
    limit: {{amount: 125, unit: Tokens}}
    window: {{rolling: 24h}}
    onBudgetExceeded: Block
  - name: shared
    subject: {{group: auditors}}
    limit: {{amount: 1000, unit: Tokens}}
    onBudgetExceeded: Audit
  - name: scoped
    subject: {{user: auditor, group: auditors}}
    limit: {{amount: 100, unit: Tokens}}
    onBudgetExceeded: Audit
  - name: outsider
    subject: {{user: auditor, group: other-team}}
    limit: {{amount: 100, unit: Tokens}}
    onBudgetExceeded: Audit
  models:
  - name: team/fast
    provider: openAI
    params:
      model: gpt-4o-mini
      baseUrl: http://127.0.0.1:{service.server_port}/v1
""",
    )

    def rows(user):
        return {r["id"]: r for r in request(port, BUDGETS, **auth(user))["resources"]}

    def reset(user, row, expected, **change):
        s = row.get("budgetStatus") or row["budgetScopes"][0]
        body = dict(
            name=row["id"], subject=s["subject"], windowStart=s["window"]["start"]
        )
        request(
            port,
            RESET,
            "POST",
            body | change,
            expected,
            **auth(user),
            **{"If-Match": row["resetVersion"]},
        )

    def chat():
        request(
            gateway.llm,
            "/v1/chat/completions",
            "POST",
            {"model": "team/fast", "messages": [{"role": "user", "content": "Hello"}]},
        )

    try:
        with gateway.running(binary):
            for _ in range(11):
                chat()

            def used():
                return rows("alice")["personal"]["budgetStatus"]["usage"]["used"]

            eventually(lambda: used() == "110")
            admin = rows("operator")
            assert set(rows("alice")) == {"personal"}
            assert set(rows("auditor")) == {"scoped"}
            assert all("resetVersion" not in r for r in rows("reader").values())
            assert admin["personal"]["budgetStatus"]["usage"]["remaining"] == "0"
            assert admin["shared"]["budgetStatus"]["usage"]["used"] == "110"
            for user in ("alice", "reader", "auditor"):
                reset(user, admin["personal"], 403)
            reset("auditor", admin["scoped"], 200)
            reset(
                "operator",
                admin["personal"] | {"resetVersion": admin["shared"]["resetVersion"]},
                412,
            )
            reset("operator", admin["personal"], 412, windowStart=1)
            reset("operator", admin["personal"], 412, subject={"user": "bob"})
            reset("operator", admin["models"], 412, subject={"model": "unobserved"})
            assert used() == "110"
            if os.environ.get("AGW_TEST_BROWSER") == "1":
                subprocess.run(
                    ["node", Path(__file__).with_name("budgets.cjs")],
                    check=True,
                    input=json.dumps(
                        {
                            "port": port,
                            "headers": {
                                u: auth(u) for u in ("alice", "reader", "operator")
                            },
                        }
                    ),
                    text=True,
                    timeout=90,
                )
            else:
                reset("operator", admin["personal"], 200)
            assert used() == "0"
            reset("operator", admin["models"], 200)
            chat()
            eventually(lambda: used() == "10")
            current = rows("operator")
            assert current["models"]["budgetScopes"][0]["usage"]["used"] == "10"
            assert current["shared"]["budgetStatus"]["usage"]["used"] == "120"
            print("Budget scopes, management access and reset verified")
    finally:
        service.shutdown()
        service.server_close()
