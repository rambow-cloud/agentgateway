"""Check metering, reservations, spool replay and accounting on a disposable store."""

import json
import os
import threading
import time
import uuid
from concurrent.futures import ThreadPoolExecutor
from datetime import UTC, datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from fleet_check import port
from verify import WAIT, Gateway, eventually, request


class Model(BaseHTTPRequestHandler):
    pause = threading.Event()
    started = threading.Event()
    missing = False
    retry = False

    def log_message(self, *args):
        pass

    def do_GET(self):
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b'{"ok":true}')

    def do_POST(self):
        payload = json.loads(self.rfile.read(int(self.headers.get("Content-Length"))))
        if payload.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            chunk = {
                "id": "chatcmpl-live",
                "object": "chat.completion.chunk",
                "created": 123,
                "model": "gpt-4o-mini",
                "choices": [
                    {"index": 0, "delta": {"content": "data"}, "finish_reason": None}
                ],
            }
            try:
                for _ in range(100):
                    self.wfile.write(b"data: " + json.dumps(chunk).encode() + b"\n\n")
                    self.wfile.flush()
                    time.sleep(0.05)
            except (ConnectionError, BrokenPipeError):
                pass
            return
        if Model.retry:
            Model.retry = False
            self.send_response(503)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"error":{"message":"busy","type":"unavailable"}}')
            return
        self.started.set()
        self.pause.wait(10)
        reply = {
            "id": "chatcmpl-demo",
            "object": "chat.completion",
            "created": 123,
            "model": "gpt-4o-mini",
            "choices": [
                {
                    "index": 0,
                    "message": {"role": "assistant", "content": "private-response"},
                    "finish_reason": "stop",
                }
            ],
        }
        if self.missing == "empty":
            reply["usage"] = {}
        elif not self.missing:
            reply["usage"] = {
                "prompt_tokens": 6,
                "completion_tokens": 4,
                "total_tokens": 10,
                "prompt_tokens_details": {"cached_tokens": 2},
            }
        body = json.dumps(reply).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def check(tmp, binary, issuer, jwks, auth):
    import psycopg

    db = psycopg.connect(os.environ["AGW_TEST_TENANT_DATABASE_URL"], autocommit=True)
    service = ThreadingHTTPServer(("127.0.0.1", 0), Model)
    threading.Thread(target=service.serve_forever, daemon=True).start()
    folder = Path(tmp)
    api = port()
    mcp_port = port()
    spec = folder / "openapi.json"
    spec.write_text(
        json.dumps(
            {
                "openapi": "3.0.3",
                "info": {"title": "test", "version": "1.0.0"},
                "paths": {
                    "/ping": {
                        "get": {
                            "operationId": "ping",
                            "responses": {
                                "200": {
                                    "description": "ok",
                                    "content": {
                                        "application/json": {
                                            "schema": {"type": "object"}
                                        }
                                    },
                                }
                            },
                        }
                    }
                },
            }
        )
    )
    schema = json.loads(spec.read_text())
    schema["paths"]["/hidden"] = json.loads(json.dumps(schema["paths"]["/ping"]))
    schema["paths"]["/hidden"]["get"]["operationId"] = "hidden"
    spec.write_text(json.dumps(schema))
    catalog = folder / "prices.json"

    def set_price(rate):
        catalog.write_text(
            json.dumps(
                {
                    "providers": {
                        "openai": {
                            "models": {
                                "gpt-4o-mini": {"rates": {"input": rate, "output": "1"}}
                            }
                        }
                    }
                }
            )
        )

    set_price("1")
    base = (
        Path(__file__)
        .with_name("config.yaml")
        .read_text()
        .replace(
            'apiKey: "${OPENAI_API_KEY}"',
            f"baseUrl: http://127.0.0.1:{service.server_port}/v1",
        )
    )
    base = base.replace("  rbac:", f"  modelCatalog:\n  - file: {catalog}\n  rbac:")
    base = base.replace(
        "    apiKey:\n", "    retry: {attempts: 1, codes: [503]}\n    apiKey:\n"
    )
    base = base.replace(
        "  rbac:",
        """  metering:
    outbox: "${OUTBOX}"
    gateway: "${NODE}"
    priceVersion: local-2026
    costCenters:
    - {organization: a, workspace: eng, name: engineering, allocationBps: 12500, mcpUsers: [alice]}
    budgets:
    - name: monthly
      subject: {organization: b, workspace: eng, user: bob}
      limit: {unit: Tokens, amount: 10}
      reserve: 10
      timeZone: UTC
      onBudgetExceeded: Block
    - name: monthly
      subject: {organization: b, user: carol}
      limit: {unit: Tokens, amount: 10}
      reserve: 10
      timeZone: UTC
      onBudgetExceeded: Block
    - name: monthly
      subject: {organization: a}
      limit: {unit: Tokens, amount: 50}
      reserve: 30
      timeoutSeconds: 1
      timeZone: UTC
      thresholds: [20,40,100]
      onBudgetExceeded: Block
    - name: usd
      subject: {organization: a}
      limit: {unit: USD, amount: 2}
      reserve: 1
      timeZone: UTC
      onBudgetExceeded: Block
    - name: warning
      subject: {organization: a, workspace: eng}
      limit: {unit: Tokens, amount: 10}
      reserve: 10
      timeZone: Asia/Shanghai
      thresholds: [50,100]
      onBudgetExceeded: Audit
  rbac:""",
    )
    management = f"""
mcp:
  port: {mcp_port}
  targets:
  - name: local
    openapi:
      schema:
        file: {spec}
      host: 127.0.0.1:{service.server_port}
  policies:
    mcpAuthorization:
      rules:
      - 'mcp.tool.name == "ping"'
    mcpAuthentication:
      resourceMetadata:
        resource: http://127.0.0.1:{mcp_port}/mcp
      mode: strict
      issuer: {issuer}
      audiences: [ui]
      jwks:
        file: {jwks}
gateways:
  management:
    port: {api}
ui:
  gateways: management
  policies:
    jwtAuth:
      issuer: {issuer}
      audiences: [ui]
      jwks:
        file: {jwks}
"""
    w = Gateway(tmp, False, base + management)
    r = Gateway(tmp, True, base)
    for node, name in [(w, "east"), (r, "west")]:
        node.env.update(OUTBOX=str(folder / name), NODE=name)
    admin = auth("platform-admin")
    period = datetime.now(UTC).strftime("%Y-%m")
    endpoint = f"/api/accounting?organization=a&period={period}"

    def write(action, **args):
        access = "/api/config/access"
        generation = request(w.admin, access)["generation"]
        return request(
            w.admin,
            access + WAIT,
            "PUT",
            dict(action=action, **args),
            **{"If-Match": str(generation)},
        )

    def read():
        return request(w.admin, endpoint)

    def count():
        return db.execute("SELECT count(*) FROM agw_charges").fetchone()[0]

    def run(node, expected=200, credential=None):
        return request(
            node.llm,
            "/v1/chat/completions",
            "POST",
            {
                "model": "team/fast",
                "messages": [{"role": "user", "content": "private-prompt"}],
            },
            expected,
            Authorization=f"Bearer {credential or key}",
        )

    def csv(month, organization="a"):
        with urlopen(
            f"http://127.0.0.1:{w.admin}/api/accounting/export?organization={organization}&period={month}"
        ) as resp:
            return resp.read()

    try:
        with w.running(binary), r.running(binary):
            assert count() == 0, "Use an empty database"
            write("saveUser", value={"id": "alice", "name": "Alice"})
            write(
                "saveOrganization",
                value={
                    "id": "a",
                    "name": "A",
                    "members": ["alice"],
                    "admins": [],
                    "allowedModels": ["team/*"],
                },
            )
            write(
                "saveWorkspace",
                value={
                    "organization": "a",
                    "id": "eng",
                    "name": "Eng",
                    "allowedModels": ["team/fast"],
                },
            )
            scope = {"organization": "a", "workspace": "eng", "user": "alice"}
            write(
                "saveBinding",
                value={
                    "scope": scope,
                    "role": "developer",
                    "allowedModels": ["team/fast"],
                },
            )
            key = write("issueKey", scope=scope, name="test")["key"]
            eventually(lambda: w.generation() == r.generation())
            request(api, endpoint, status=403, **auth("alice"))
            request(
                api,
                endpoint.replace("accounting?", "accounting/export?"),
                status=403,
                **auth("alice"),
            )
            with ThreadPoolExecutor() as executor:
                pending = executor.submit(run, w)
                try:
                    assert Model.started.wait(6), (
                        pending.exception()
                        if pending.done()
                        else "provider not reached"
                    )
                    time.sleep(2)  # live request must outlast its one-second lease
                    run(r, 429)
                finally:
                    Model.pause.set()
                pending.result()
            eventually(lambda: count() == 1)
            first = read()
            print("First response", first["statement"]["totals"], first["budgets"])
            assert first["statement"]["totals"]["tokens"] == "10"
            assert first["statement"]["lines"][0]["cached"] == 2
            assert first["budgets"][0]["used"] == "10"
            print("Concurrent hard cap and provider usage verified")
            set_price("2")
            time.sleep(2)
            # Force delivery transactions to roll back while the request path is live.
            db.execute("ALTER TABLE agw_charges RENAME TO test_unavailable")
            try:
                run(r)

                def spooled():
                    return list((folder / "west").glob("*.usage"))

                eventually(spooled)
                original = spooled()[0]
                saved = original.read_bytes()
                eventually(
                    lambda: (
                        db.execute(
                            "SELECT count(*) FROM agw_team_holds WHERE state='expired'"
                        ).fetchone()[0]
                        == 1
                    )
                )
                assert db.execute(
                    "SELECT used,reserved FROM agw_team_months WHERE name='monthly'"
                ).fetchone() == (10, 0)
                assert all(
                    v not in saved
                    for v in [b"private-prompt", b"private-response", key.encode()]
                )
            finally:
                db.execute("ALTER TABLE test_unavailable RENAME TO agw_charges")
            eventually(lambda: count() == 2 and not original.exists())
            other = folder / "east" / original.name
            other.write_bytes(saved)
            eventually(lambda: not other.exists())
            assert count() == 2
            assert read()["budgets"][0]["used"] == "20"
            costs = read()["statement"]["lines"]
            print("Price reload", [(l["priceVersion"], l["supplier"]) for l in costs])
            assert len({l["priceVersion"] for l in costs}) == 2
            assert len({l["supplier"] for l in costs}) == 2
            assert db.execute("SELECT count(*) FROM agw_team_alerts").fetchone()[0] == 4
            assert set(read()["statement"]["groups"]["gateway"]) == {"east", "west"}
            print(
                "Outage recovery, cross-gateway replay and alert deduplication verified"
            )
            Model.missing = "empty"
            run(r)
            eventually(lambda: count() == 3)
            assert read()["statement"]["totals"]["unknown"] >= 1
            assert read()["budgets"][0]["used"] == "50"
            usd = next(b for b in read()["budgets"] if b["unit"] == "USD")
            assert usd["unknown"] == 1 and usd["used"].startswith("1."), usd
            run(w, 429)
            old = "2024-01"
            history = endpoint.replace(period, old)
            change = {
                "action": "adjust",
                "id": str(uuid.uuid4()),
                "workspace": "eng",
                "center": "=danger",
                "reason": "=formula",
                "category": "subscription",
                "amount": "1.000000001",
            }
            request(api, history, "POST", change, **admin)
            request(api, history, "POST", change, 409, **admin)
            request(api, history, "POST", {"action": "close"}, **admin)
            request(
                api,
                history.replace(old, "2024-03"),
                "POST",
                {"action": "close"},
                **admin,
            )
            request(api, history.replace(old, "2024-%201"), status=400, **admin)
            before = csv(old)
            assert (
                b"'=formula" in before
                and b"'=danger" in before
                and b"1.000000001" in before
            )
            late = json.loads(saved)
            late["id"] = str(uuid.uuid4())
            late["startedMs"] = 1704067200000
            late["completedMs"] = 1704067200100
            late["priceVersion"] = "legacy"
            late["attempts"][0]["nanos"] = 400
            late["attempts"][0]["interrupted"] = True
            late["attempts"][0]["streaming"] = True
            late["attempts"].append(
                dict(late["attempts"][0], attempt=1, interrupted=False)
            )
            (folder / "west" / (late["id"] + ".usage")).write_text(json.dumps(late))
            eventually(lambda: count() == 5)
            assert before == csv(old)
            statement = request(w.admin, history.replace(old, "2024-02"))["statement"]
            assert statement["totals"]["supplier"] == "0.000000800"
            assert statement["totals"]["allocation"] == "0.000001000"
            for key_name, value in [
                ("gateway", "west"),
                ("workspace", "eng"),
                ("user", "alice"),
                ("model", statement["lines"][0]["model"]),
                ("costCenter", "engineering"),
            ]:
                assert statement["groups"][key_name][value] == statement["totals"]
            assert statement["lines"][0]["serviceMonth"] == old
            print(
                "Close, CSV safety, fixed-precision groups, late attempts and snapshot immutability verified"
            )
            feb = history.replace(old, "2024-02")
            request(
                api,
                feb,
                "POST",
                dict(change, id=str(uuid.uuid4()), amount="-1.25"),
                **admin,
            )
            assert b",-1.250000000," in csv("2024-02")
            request(api, feb, "POST", {"action": "close"}, **admin)
            headers = dict(
                auth("alice"),
                Accept="application/json, text/event-stream",
                **{"Content-Type": "application/json"},
            )

            def rpc(method, params, idx=None):
                payload = {"jsonrpc": "2.0", "method": method, "params": params}
                if idx:
                    payload["id"] = idx
                with urlopen(
                    Request(
                        f"http://127.0.0.1:{mcp_port}/mcp",
                        json.dumps(payload).encode(),
                        headers,
                    ),
                    timeout=10,
                ) as resp:
                    sid = resp.headers.get("mcp-session-id")
                    if sid:
                        headers["Mcp-Session-Id"] = sid
                    if not idx:
                        return
                    if resp.headers.get_content_type() == "application/json":
                        reply = json.load(resp)
                    else:
                        reply = next(
                            json.loads(line[5:])
                            for line in resp
                            if line.startswith(b"data:")
                        )
                    if idx in [4, 5]:
                        assert "error" in reply or reply.get("result", {}).get(
                            "isError"
                        ), reply
                        return
                    assert "result" in reply, reply
                    return reply["result"]

            rpc(
                "initialize",
                {
                    "protocolVersion": "2025-06-18",
                    "capabilities": {},
                    "clientInfo": {"name": "test", "version": "1"},
                },
                1,
            )
            rpc("notifications/initialized", {})
            tool = rpc("tools/list", {}, 2)["tools"][0]["name"]
            assert not rpc("tools/call", {"name": tool, "arguments": {}}, 3).get(
                "isError"
            )
            for idx, name in [(4, tool.replace("ping", "hidden")), (5, "absent")]:
                try:
                    rpc("tools/call", {"name": name, "arguments": {}}, idx)
                except HTTPError as error:
                    assert error.code in {400, 403, 404}
            eventually(lambda: count() == 6)
            time.sleep(0.7)
            assert count() == 6
            assert read()["statement"]["totals"]["tools"] == 1
            print("MCP verified with signed JWT, one tool call, no discovery charges")
            write(
                "saveOrganization",
                value={
                    "id": "b",
                    "name": "B",
                    "members": ["alice"],
                    "admins": [],
                    "allowedModels": ["team/*"],
                },
            )
            write(
                "saveWorkspace",
                value={
                    "organization": "b",
                    "id": "eng",
                    "name": "Eng",
                    "allowedModels": ["team/fast"],
                },
            )
            scope["organization"] = "b"
            write(
                "saveBinding",
                value={
                    "scope": scope,
                    "role": "developer",
                    "allowedModels": ["team/fast"],
                },
            )
            key = write("issueKey", scope=scope, name="stream")["key"]
            Model.missing = True
            run(w)
            eventually(lambda: count() == 7)
            assert db.execute(
                "SELECT tokens,supplier_nanos FROM agw_charges WHERE event_id IN (SELECT id FROM agw_usage_events WHERE organization='b')"
            ).fetchall() == [(None, None)]
            Model.missing = False
            Model.retry = True
            run(w)
            eventually(lambda: count() == 9)
            assert db.execute(
                "SELECT count(distinct event_id),sum(tokens) FROM agw_charges WHERE event_id IN (SELECT id FROM agw_usage_events WHERE organization='b')"
            ).fetchone() == (2, 10)
            with urlopen(
                Request(
                    f"http://127.0.0.1:{w.llm}/v1/chat/completions",
                    json.dumps(
                        {
                            "model": "team/fast",
                            "stream": True,
                            "messages": [{"role": "user", "content": "test"}],
                        }
                    ).encode(),
                    {
                        "Content-Type": "application/json",
                        "Authorization": f"Bearer {key}",
                    },
                ),
                timeout=10,
            ) as resp:
                assert resp.readline().startswith(b"data:")
            eventually(lambda: count() == 10)
            streamed = db.execute(
                "SELECT interrupted,streaming FROM agw_charges WHERE event_id IN (SELECT id FROM agw_usage_events WHERE organization='b') AND streaming"
            ).fetchall()
            assert streamed == [(True, True)], streamed
            print(
                "Live 503 retry and client disconnect after the first SSE frame verified"
            )

            write(
                "onboard",
                users=[dict(id=u, name="Team member") for u in ("bob", "carol")],
                organization="b",
                workspace="eng",
                role="developer",
                allowedModels=["team/fast"],
            )

            def issue(user):
                return write("issueKey", scope=dict(scope, user=user), name="personal")[
                    "key"
                ]

            key, second, independent = issue("bob"), issue("bob"), issue("carol")
            eventually(lambda: w.generation() == r.generation())
            Model.started.clear()
            Model.pause.clear()
            with ThreadPoolExecutor() as executor:
                pending = executor.submit(run, w)
                try:
                    assert Model.started.wait(6)
                    run(r, 429, second)
                finally:
                    Model.pause.set()
                pending.result()
            eventually(lambda: count() == 11)
            run(r, 429, second)
            run(r, credential=independent)
            eventually(lambda: count() == 12)
            report = request(
                w.admin, endpoint.replace("organization=a", "organization=b")
            )
            assert {
                (b["user"], b["used"], b["reserved"]) for b in report["budgets"]
            } == {("bob", "10", "0"), ("carol", "10", "0")}
            users = report["statement"]["groups"]["user"]
            assert users["bob"]["tokens"] == users["carol"]["tokens"] == "10"
            assert users["bob"]["allocation"] == users["carol"]["allocation"]
            assert b'"alice"' in csv(period) and b'"bob"' not in csv(period)
            print(
                "Cross-key reservations, two replicas, tenant and user attribution verified"
            )
            # The directory may retire a scope, but a completed charge must never
            # depend on looking up a live workspace, account or virtual key.
            original = csv(period, "b")
            assert b'"bob"' in original
            write("suspendUser", id="bob")
            eventually(lambda: w.generation() == r.generation())
            for node in (w, r):
                assert node.models(key) == node.models(second) == []
                assert node.models(independent) == ["team/fast"]
            assert original == csv(period, "b")
            write("resumeUser", id="bob")
            eventually(lambda: w.generation() == r.generation())
            assert w.models(key) == r.models(second) == ["team/fast"]
            directory = request(w.admin, "/api/config/access")
            for credential in directory["keys"]:
                if credential["scope"]["organization"] == "b":
                    write("revokeKey", id=credential["id"])
            for binding in directory["bindings"]:
                if binding["scope"]["organization"] == "b":
                    write("removeBinding", scope=binding["scope"])
            write("removeWorkspace", organization="b", id="eng")
            org = next(o for o in directory["organizations"] if o["id"] == "b")
            write("saveOrganization", value=dict(org, members=[]))
            write("removeOrganization", id="b")
            assert original == csv(period, "b")
            archived = request(
                w.admin, endpoint.replace("organization=a", "organization=b")
            )
            assert archived["statement"] == report["statement"]
            assert "b" in archived["organizations"]
            print(
                "Statement and CSV preserved after organization and workspace archival"
            )
    finally:
        db.close()
        service.shutdown()
        service.server_close()
