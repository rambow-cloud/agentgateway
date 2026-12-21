"""Exercise signed release approvals against a writer and a read-only gateway."""

import socket
import tempfile
from urllib.error import HTTPError
from urllib.request import urlopen

from verify import KEYS, Gateway, eventually, request


def port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def check(tmp, binary, issuer, jwks, auth):
    base = """
config:
  fleet:
    name: production
  storage:
    mode: hybrid
  database:
    url: "${DATABASE_URL}"
  logging:
    database:
      enabled: false
  rbac:
    issuer: ISSUER
    admins: [author, reviewer]
gateways:
  public:
    port: ${PUBLIC_PORT}
  management:
    port: ${MANAGEMENT_PORT}
ui:
  gateways: management
  policies:
    jwtAuth:
      issuer: ISSUER
      audiences: [ui]
      jwks:
        file: JWKS
""".replace("ISSUER", issuer).replace("JWKS", str(jwks))
    w = Gateway(tmp, False, base)
    serving = base.split("  management:", 1)[0]
    r = Gateway(tmp, True, serving)
    for node, name in [(w, "blue"), (r, "green")]:
        node.env.update(
            FLEET_GATEWAY_NAME=name,
            PUBLIC_PORT=str(node.llm),
            MANAGEMENT_PORT=str(port()),
        )
    api = int(w.env["MANAGEMENT_PORT"])
    endpoint = "/api/config/fleet"

    def read():
        return request(api, endpoint, **auth("author"))

    def write(action, user="author", status=200, revision=None, **args):
        generation = read()["generation"] if revision is None else revision
        return request(
            api,
            endpoint,
            "POST",
            dict(action=action, **args),
            status,
            **auth(user),
            **{"If-Match": str(generation)},
        )

    def live(node):
        try:
            with urlopen(f"http://127.0.0.1:{node.llm}/rollout", timeout=2) as response:
                return response.read().decode()
        except HTTPError as err:
            assert err.code == 404, err.code
            return None

    def route(target, body="blue", gateway="public"):
        return {
            "kind": "traffic.route",
            "scopes": [target],
            "value": {
                "name": "rollout",
                "gateways": gateway,
                "matches": [{"path": {"exact": "/rollout"}}],
                "policies": {"directResponse": {"body": body, "status": 200}},
            },
        }

    def exercise(legacy):
        eventually(lambda: len(read()["instances"]) == 2)
        assert {i["gateway"] for i in read()["instances"]} == {"blue", "green"}
        assert len({i["baseline"] for i in read()["instances"]}) == 1
        before = read()["generation"]
        request(api, "/api/costs/refresh-base", "POST", {}, 403, **auth("author"))
        request(
            legacy.admin,
            "/api/config/resources/traffic.route",
            "PUT",
            {"resources": [{"value": route("fleet:production")["value"]}]},
            500,
        )
        assert read()["generation"] == before
        request(
            api,
            "/api/config/access",
            "PUT",
            {"action": "saveUser", "value": {"id": "member", "name": "Member"}},
            **auth("author"),
            **{"If-Match": str(before)},
        )
        assert read()["generation"] == before + 1
        print("Legacy writers fenced and directory updates verified")
        request(api, endpoint, status=403, **auth("dev"))
        request(api, KEYS, "PUT", {"resources": []}, 403, **auth("author"))
        request(
            w.admin,
            endpoint,
            "POST",
            {"action": "propose", "entries": [], "reason": "bypass"},
            403,
        )
        canary = route("gateway:blue")
        listener = {
            "kind": "traffic.gateway",
            "scopes": ["gateway:green"],
            "value": {"name": "isolated", "port": port()},
        }
        for entries in [
            [canary, canary],
            [route("gateway:missing")],
            [route("fleet:other")],
            [route("gateway:green", gateway="management")],
            [route("fleet:production", gateway="management")],
            [listener, route("gateway:blue", gateway="isolated")],
            [listener, route("fleet:production", gateway="isolated")],
        ]:
            write(
                "propose",
                entries=entries,
                reason="invalid target or dependency",
                status=422,
            )
        generation = read()["generation"]
        proposal = write("propose", entries=[canary], reason="Canary")["id"]
        write("approve", id=proposal, status=403)
        write("publish", id=proposal, status=403)
        write("approve", "reviewer", id=proposal)
        write("publish", id=proposal, entries=[], status=422)
        other = write(
            "propose", entries=[route("fleet:production")], reason="Concurrent"
        )["id"]
        write("approve", "reviewer", id=other)
        write("publish", id=proposal)
        eventually(lambda: live(w) == "blue" and live(r) is None)
        write("publish", id=other, status=409)
        write("publish", id=other, status=409, revision=generation)
        print(
            "Targeting, scoped dependencies, self-review, approval and stale publication verified"
        )
        next_id = write(
            "propose",
            entries=[canary, route("gateway:green", "green")],
            reason="Promote",
        )["id"]
        write("approve", "reviewer", id=next_id)
        gen = write("publish", id=next_id)["generation"]
        eventually(lambda: live(w) == "blue" and live(r) == "green")
        eventually(lambda: all(i["applied"] == gen for i in read()["instances"]))
        r.project(serving + "\nfrontendPolicies: {}\n")
        eventually(
            lambda: any(
                i["status"] == "Different config file" for i in read()["instances"]
            )
        )
        for entries in [[canary], [route("fleet:production")]]:
            write(
                "propose",
                entries=entries,
                reason="Drifted deletion or fleet update",
                status=409,
            )
        write("rollback", id=next_id, reason="Drifted rollback", status=409)
        r.project(serving)
        eventually(
            lambda: all(i["status"] == "Up to date" for i in read()["instances"])
        )
        write("rollback", id=next_id, reason="", status=422)
        write("rollback", id=proposal, reason="wrong release", status=409)
        rollback = write("rollback", id=next_id, reason="Restore canary")["id"]
        eventually(lambda: live(w) == "blue" and live(r) is None)
        entry = next(i for i in read()["releases"] if i["id"] == rollback)
        assert entry["rollbackOf"] == next_id and entry["executor"] == "author"
        events = request(w.admin, "/api/audit?resource=release")["events"]
        assert any(
            e["resourceId"] == rollback and e["action"] == "rollback" for e in events
        )
        print("Two gateway promotion, rollback and audit verified", flush=True)
        r.project(serving + "\n# simulated drift\nfrontendPolicies: {}\n")
        eventually(
            lambda: any(
                i["status"] == "Different config file" for i in read()["instances"]
            )
        )
        write(
            "propose",
            entries=[route("gateway:green")],
            reason="unmatched file",
            status=409,
        )
        r.project(serving + "\ninvalid: [\n")
        eventually(lambda: not r.reload()["synchronized"])
        assert live(r) is None and live(w) == "blue"
        r.project(serving)
        eventually(lambda: r.reload()["synchronized"])
        print("Drift and last known valid configuration verified")

    with tempfile.TemporaryDirectory() as existing:
        legacy = Gateway(
            existing, False, serving.replace("  fleet:\n    name: production\n", "")
        )
        legacy.env["PUBLIC_PORT"] = str(legacy.llm)
        with legacy.running(binary), w.running(binary), r.running(binary):
            exercise(legacy)
