"""Verify Standalone RBAC with two real processes, a disposable database and short-lived test JWTs."""

import base64
import json
import os
import socket
import subprocess
import sys
import tempfile
import time
from urllib.error import HTTPError
from urllib.request import Request, urlopen
from concurrent.futures import ThreadPoolExecutor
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
        + b64(
            {
                "iss": issuer,
                "sub": user,
                "aud": "ui",
                "groups": ["other", "auditors"] if user == "auditor" else [],
                "iat": int(time.time()),
                "exp": int(time.time() + 1200),
            }
        )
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
    if "--budgets" in sys.argv:
        import budget_check

        return budget_check.check(tmp, binary, issuer, jwks, auth, port)
    if "--owners" in sys.argv:
        import owner_check

        return owner_check.check(tmp, binary, issuer, jwks, auth, port)
    if "--archive" in sys.argv:
        import archive_check

        return archive_check.check(tmp, binary, issuer, jwks, auth)
    if "--usage" in sys.argv:
        import usage_check

        return usage_check.check(tmp, binary, issuer, jwks, auth)
    if "--fleet" in sys.argv:
        import fleet_check

        return fleet_check.check(tmp, binary, issuer, jwks, auth)
    base = Path(__file__).with_name("config.yaml").read_text()
    # Keep even a mistakenly allowed test call off the provider network.
    base = base.replace('apiKey: "${OPENAI_API_KEY}"', "baseUrl: http://127.0.0.1:1/v1")
    base = base.replace(
        "    admins: [platform-admin]",
        """    admins: [platform-admin]
    policies:
    - name: activity
      subjects: [{user: dev}, {user: reader}]
      grants:
      - {resource: logs, access: view, scope: {owner: self}}
      - {resource: llm.budget, access: view, scope: {owner: self}}
    - name: inspect
      subjects: [{group: auditors}]
      grants: [{resource: audit, access: view}]
    - name: download
      subjects: [{user: exporter}]
      grants: [{resource: audit, access: export}]""",
    )
    base = base.replace("enabled: false", "enabled: true")
    management = (
        base
        + f"""
roleBindings:
- roles: [suspended]
  subjects: [{{user: suspended}}]
gateways:
  management:
    port: {port}
ui:
  gateways: management
  policies:
    authorization:
      rules:
      - deny: 'ent.has_role("suspended")'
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
        request(port, endpoint, status=403, **auth("suspended"))
        w.file.write_text(w.baseline.replace("user: suspended", "user: another"))

        def role_revoked():
            try:
                return get("suspended")["principal"]["subject"] == "suspended"
            except AssertionError:
                return False

        eventually(role_revoked)
        w.file.write_text(w.baseline)

        def role_restored():
            try:
                request(port, endpoint, status=403, **auth("suspended"))
                return True
            except AssertionError:
                return False

        eventually(role_restored)
        print("HTTP traffic role removed and restored without restart")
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

        dept = dict(
            organization="a", id="org", name="Engineering", kind="department",
            members=[], grants=[dict(workspace="same", role="developer", allowedModels=["team/fast"])],
        )
        team = dict(
            organization="a", id="team", name="App", kind="group",
            parent="org", members=["dev"], grants=[],
        )
        write("saveGroup", user="owner", value=dept)
        write("saveGroup", user="owner", value=team)
        write("saveGroup", user="owner", value=dict(team, members=["owner"]), status=403)
        write("saveGroup", user="owner", value=dict(team, members=["other"]), status=422)
        write("saveGroup", user="dev", value=team, status=403)
        assert not get("dev")["groups"]
        write(
            "onboard", users=[dict(id="dev", name="dev")], organization="a",
            workspace="same", role="viewer", allowedModels=[], status=422,
        )
        inherited = write("issueKey", user="dev", scope=scope("dev"), name="team")
        eventually(lambda: r.generation() == inherited["generation"])
        assert r.models(inherited["key"]) == ["team/fast"]
        write("reviewAccess", user="dev", scope=scope("dev"), keep=True, status=403)
        write("reviewAccess", user="owner", scope=scope("dev"), keep=True)
        assert get("owner")["reviews"][0]["reviewer"] == "owner"
        assert not get("dev")["reviews"]
        changed = [dict(dept["grants"][0], role="viewer")]
        write("saveGroup", user="owner", value=dict(dept, grants=changed))
        assert not get("owner")["reviews"]
        write("saveGroup", user="owner", value=dept)
        bind("dev", "viewer", models=[])
        denied = write("reviewAccess", user="owner", scope=scope("dev"), keep=False)
        eventually(lambda: r.generation() == denied["generation"])
        r.models(inherited["key"], 401)
        assert get("owner")["exclusions"] == [scope("dev")]
        assert not get("dev")["bindings"]
        proposal = dict(scope=scope("dev"), role="developer", allowedModels=["team/fast"])
        for actor, invite in [("dev", False), ("owner", True)]:
            write("proposeAccess", user=actor, invitation=invite, binding=proposal, status=403)
        write("restoreInheritance", user="dev", scope=scope("dev"), status=403)
        write("restoreInheritance", user="owner", scope=scope("dev"))
        assert not get()["keys"]
        inherited = write("issueKey", user="dev", scope=scope("dev"), name="restored")
        removed = write("removeGroup", user="owner", organization="a", id="team")
        eventually(lambda: r.generation() == removed["generation"])
        r.models(inherited["key"], 401)
        assert not get()["keys"]
        write("removeGroup", user="owner", organization="a", id="org")
        print("Department inheritance, tenant isolation and key revocation verified")

        original = next(o for o in get()["organizations"] if o["id"] == "a")
        write("saveOrganization", value=dict(original, admins=[]), status=422)
        write("offboardUser", id="owner", status=422)
        write("saveOrganization", value=dict(original, admins=["owner", "dev"]))
        write("saveOrganization", value=dict(original, provisioner="sync-a"))
        changes = request(
            port, "/api/audit?resource=organizationMember&organization=a", **auth("auditor")
        )["events"]
        assert {
            "Organization role member → administrator + member",
            "Organization role administrator + member → member",
        } <= {
            e["summary"]
            for e in changes
            if e["target"] == "dev" and e["actor"] == "platform-admin" and e["status"] == 200
        }
        scim = "/api/scim/a/v2/"
        service = auth("sync-a")
        request(port, scim + "Users", status=403, **auth("owner"))
        request(port, "/api/scim/b/v2/Users", status=403, **service)
        person = dict(userName="scim-dev", displayName="Engineer", externalId="100")
        request(port, scim + "Users", "POST", person, 201, **service)

        def scim_write(path, method, data, **headers):
            req = Request(
                f"http://127.0.0.1:{port}{path}",
                json.dumps(data).encode(),
                {"Content-Type": "application/scim+json", **service, **headers},
                method=method,
            )
            try:
                with urlopen(req, timeout=10) as response:
                    return response.status
            except HTTPError as error:
                with error:
                    assert error.headers.get_content_type() == "application/scim+json"
                    assert error.headers["X-Agentgateway-Audit-Id"]
                    result = json.load(error)
                    assert result["status"] == str(error.code)
                    assert result["schemas"] == ["urn:ietf:params:scim:api:messages:2.0:Error"]
                    assert "scim-dev" not in str(result) and "@" not in str(result)
                    return error.code

        def rejected(path, method, data, status, **headers):
            assert scim_write(path, method, data, **headers) == status

        rejected(scim + "Users", "POST", person, 409)
        result = request(
            port, scim + "Users?filter=userName%20eq%20%22scim-dev%22", **service
        )
        assert result["totalResults"] == 1
        uid = result["Resources"][0]["id"]
        user_url = scim + "Users/" + uid
        email = dict(value="dev@example.org", primary=True)
        profile = request(port, user_url, **service)
        update = dict(Operations=[dict(op="replace", path="emails", value=[email])])
        version = {"If-Match": profile["meta"]["version"]}
        saved = request(port, user_url, "PATCH", update, **service, **version)
        assert saved["emails"] == [email] and saved["id"] == uid
        rejected(user_url, "PATCH", update, 412, **version)
        rejected(user_url, "PUT", dict(person, admins=["scim-dev"]), 400)
        rejected(user_url, "PUT", dict(person, emails=[email, email]), 400)
        rejected(user_url, "PATCH", dict(update, role="global.Admin"), 400)
        add_email = dict(Operations=[dict(op="add", path="emails", value=[dict(email, type=None)])])
        assert request(port, user_url, "PATCH", add_email, **service) == saved
        clear = dict(Operations=[dict(op="remove", path="emails")])
        cleared = request(port, user_url, "PATCH", clear, **service)
        assert "emails" not in cleared
        version = {"If-Match": cleared["meta"]["version"]}
        with ThreadPoolExecutor(max_workers=2) as pool:
            writes = [
                pool.submit(scim_write, user_url, "PATCH", data, **version)
                for data in (add_email, dict(Operations=[dict(op="replace", path="displayName", value="Staff")]))
            ]
            assert sorted(f.result() for f in writes) == [200, 412]
        assert request(port, user_url, "PATCH", add_email, **service)["emails"] == [email]
        assert request(port, user_url, "PATCH", add_email, **service)["emails"] == [email]
        request(port, scim + "Users", "POST", {"userName":"staff"}, 201, **service)
        staff = request(port, scim+"Users?filter=userName%20eq%20%22staff%22", **service)["Resources"][0]["id"]
        team = dict(displayName="Team", members=[dict(value=uid), dict(value=staff)])
        request(port, scim + "Groups", "POST", team, 201, **service)
        group = get("owner")["groups"][0]
        assert not group["grants"] and not get("scim-dev")["bindings"]
        write("saveGroup", user="owner", value=dict(group, grants=dept["grants"]))
        group_url = scim + "Groups/" + group["id"]
        bind("staff", "viewer", models=[])
        previous = request(port, group_url, **service)["meta"]["version"]
        rejected(group_url, "PUT", dict(team, members=[dict(value=uid)] * 2), 400)
        rejected(group_url, "PUT", dict(team, grants=[]), 400)
        for item in [dict(value="missing"), dict(value=staff, type="Group")]:
            invalid = dict(Operations=[dict(op="remove", path="members", value=[dict(value=uid), item])])
            rejected(group_url, "PATCH", invalid, 400)
        assert request(port, group_url, **service)["members"] == team["members"]
        bad = dict(Operations=[dict(op="add", path="members", value=[dict(value="other")])])
        request(port, group_url, "PATCH", bad, 400, **service)
        key = write("issueKey", user="scim-dev", scope=scope("scim-dev"), name="test")
        eventually(lambda: r.generation() == key["generation"])
        assert r.models(key["key"]) == ["team/fast"]
        no_path = dict(Operations=[dict(op="add", value=dict(members=[]))])
        request(port, group_url, "PATCH", no_path, 400, **service)
        write("suspendUser", id="scim-dev")
        rename = dict(Operations=[dict(op="replace", path="displayName", value="New")])
        assert request(port, user_url, "PATCH", rename, **service)["active"]
        request(port, endpoint, status=403, **auth("scim-dev"))
        resumed = write("resumeUser", id="scim-dev")
        time.sleep(1.05)  # Issue a new JWT after the inclusive, second-resolution cutoff.
        eventually(lambda: r.generation() == resumed["generation"])
        assert r.models(key["key"]) == ["team/fast"]
        remove = dict(Operations=[dict(op="remove", path=f'members[value eq "{uid}"]')])
        request(port, group_url + WAIT, "PATCH", remove, **service)
        assert not get()["keys"]
        assert get("staff")["bindings"][0]["role"] == "developer"
        assert not get("scim-dev")["bindings"]
        rejected(group_url, "PUT", team, 412, **{"If-Match": previous})
        rejected(group_url, "PUT", team, 428)
        group_version = request(port, group_url, **service)["meta"]["version"]
        assert not get("scim-dev")["bindings"]
        request(port, group_url, "PUT", team, **service, **{"If-Match": group_version})
        assert get("scim-dev")["bindings"]
        inactive = dict(Operations=[dict(op="replace", path="active", value=False)])
        request(port, user_url, "PATCH", inactive, 412, **service, **{"If-Match": 'W/"0"'})
        assert not request(port, user_url, "PATCH", inactive, **service)["active"]
        assert not get("scim-dev")["bindings"]
        assert not request(port, user_url, "PUT", person, **service)["active"]
        assert request(port, group_url, **service)["members"] == [{"value": staff}]
        request(port, group_url, "PUT", dict(team, members=[]), **service)
        assert get("staff")["bindings"][0]["role"] == "viewer"
        request(port, scim+"Users/"+staff, "DELETE", status=204, **service)
        assert any(u["id"] == "scim-dev" for u in get("owner")["users"])
        sync_events = request(port, "/api/audit?actor=sync-a", **auth("auditor"))["events"]
        assert {"scimDeactivate", "scimUpdateUser", "scimUpdateGroup"} <= {
            e["action"] for e in sync_events if e["status"] == 200
        }
        request(port, user_url, "DELETE", status=204, **service)
        request(port, group_url, "DELETE", status=204, **service)
        # A failed page never grants or withdraws access. Resume with the
        # original offset, total and batch number on a fresh directory revision.
        def page(batch, offset, total, subject, full=True):
            return dict(
                organization="a", batch=batch, full=full, total=total, offset=offset,
                complete=offset + 1 == total,
                users=[dict(userName=subject, displayName=subject, active=True)],
            )

        def stage(data, status=200, actor="sync-a"):
            return write("stageSync", user=actor, value=data, status=status)

        first_page = page(10, 0, 3, "sync-one")
        stage(first_page, 403, "owner")
        stage(dict(first_page, organization="b"), 403)
        started = stage(first_page)
        assert stage(first_page) == started
        stage(page(10, 1, 3, "sync-one"), 422)
        stage(page(10, 2, 3, "sync-three"), 422)
        write("applySync", organization="a", batch=10, status=422)
        assert get("sync-a")["sync"][0]["received"] == 1
        assert get("sync-a")["sync"][0]["changes"] == []
        assert get("owner")["sync"] == []
        assert request(port, scim + "Users", **service)["totalResults"] == 0
        stage(page(10, 1, 3, "sync-two"))
        stage(page(10, 2, 3, "sync-three"))
        write("applySync", organization="a", batch=10, user="sync-a", status=403)
        write("applySync", organization="a", batch=10, user="owner", status=403)
        write("applySync", organization="a", batch=10)
        assert get()["sync"][0]["last"]["changed"] == 3
        stage(first_page, 422)
        stage(page(11, 0, 1, "sync-two", full=False))
        write("applySync", organization="a", batch=11)
        bind("sync-one", "developer")
        temporary = write("issueKey", user="sync-one", scope=scope("sync-one"), name="sync")
        eventually(lambda: r.generation() == w.generation())
        assert w.models(temporary["key"]) == r.models(temporary["key"]) == ["team/fast"]
        stage(page(12, 0, 2, "sync-two"))
        stage(dict(page(12, 1, 2, "sync-three"), complete=False), 422)
        write("applySync", organization="a", batch=12, status=422)
        people = request(port, scim+"Users", **service)["Resources"]
        assert {u["userName"] for u in people if u["active"]} == {"sync-one", "sync-two", "sync-three"}
        stage(page(12, 1, 2, "sync-three"))
        applied = write("applySync", organization="a", batch=12)
        eventually(lambda: r.generation() == applied["generation"])
        w.models(temporary["key"], 401)
        r.models(temporary["key"], 401)
        events = request(
            port, "/api/audit?resource=directorySync&organization=a", **auth("auditor")
        )["events"]
        success = next(e for e in events if e["target"] == "12" and e["action"] == "applySync" and e["status"] == 200)
        assert "Revoked 1 managed keys" in success["summary"]
        assert any(
            e["requestId"] == success["requestId"] and e["target"] == "sync-one" and e["summary"] == "Deactivate"
            for e in events
        )
        assert temporary["key"] not in str(events)
        people = request(port, scim+"Users", **service)["Resources"]
        assert {u["userName"] for u in people if u["active"]} == {"sync-two", "sync-three"}
        for u in people:
            request(port, scim+"Users/"+u["id"], "DELETE", status=204, **service)
        print("Three-page SCIM checkpoint, replay, incremental and full reconciliation verified")
        write("saveOrganization", value=original)
        assert not get()["provisioned"]
        print("Scoped SCIM provisioning, role preservation, retries and deactivation verified")

        write("proposeAccess", user="owner", invitation=True, binding=proposal, hours=8)
        invitation = get("dev")["pending"][0]["id"]
        write("decideAccess", user="owner", id=invitation, accept=True, status=403)
        write("decideAccess", user="dev", id=invitation, accept=True)
        assert get("dev")["bindings"][0]["expiresAt"] > time.time()
        write("decideAccess", user="dev", id=invitation, accept=True, status=403)
        temporary = write("issueKey", user="dev", scope=scope("dev"), name="short")
        assert w.models(temporary["key"]) == ["team/fast"]
        write("removeBinding", user="owner", scope=scope("dev"))
        w.models(temporary["key"], 401)
        changes = request(
            port, "/api/audit?resource=membership&organization=a", **auth("auditor")
        )["events"]
        assert {
            ("revokeAccess", "Effective role Developer → none. Revoke 1 keys with no remaining membership"),
            ("removeBinding", "Direct role Developer → none. Revoke 1 keys with no remaining membership"),
        } <= {
            (e["action"], e["summary"])
            for e in changes
            if e["target"] == "dev" and e["actor"] == "owner" and e["status"] == 200
        }
        write("proposeAccess", user="dev", invitation=False, binding=proposal)
        application = get("owner")["pending"][0]["id"]
        write("decideAccess", user="dev", id=application, accept=True, status=403)
        write("decideAccess", user="other", id=application, accept=True, status=403)
        write("decideAccess", user="owner", id=application, accept=True)
        assert get("dev")["bindings"] == [proposal]
        write("removeBinding", user="owner", scope=scope("dev"))
        print("Membership invitations, independent approval and key recovery verified")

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
        batch = request(
            port,
            KEYS + WAIT,
            "PUT",
            {
                "resources": [
                    {
                        "value": {
                            "scope": scope("dev", org),
                            "metadata": {"name": "private-marker"},
                            "budgets": [
                                {
                                    "name": "monthly-" + org,
                                    "limit": {"amount": 40, "unit": "Tokens"},
                                    "onBudgetExceeded": "Block",
                                }
                            ],
                        }
                    }
                    for org in ("a", "b")
                ]
            },
            **auth("platform-admin"),
        )["resources"]
        events = request(
            port,
            "/api/audit?resource=llm.apiKey&actor=platform-admin",
            **auth("auditor"),
        )["events"]
        members = [e for e in events if e["resourceId"] in {r["id"] for r in batch}]
        assert len(members) == 2 and {e["organization"] for e in members} == {"a", "b"}
        assert len({e["requestId"] for e in members}) == 1
        assert all(
            e["persistence"] == "applied" and e["target"] == "dev" for e in members
        )

        def activity(row, user="dev", status=200):
            return request(
                port,
                endpoint + "/activity?keyId=" + row["id"],
                status=status,
                **auth(user),
            )

        first, second = batch
        activity(first, "reader", 403)
        activity(first, "owner", 403)
        assert w.models(first["value"]["key"]) == ["team/fast"]
        eventually(lambda: bool(activity(first)["logs"]))
        assert not activity(second)["logs"]
        for row in batch:
            snapshot = activity(row)
            assert [b["name"] for b in snapshot["budgets"]] == [
                "monthly-" + row["value"]["scope"]["organization"]
            ]
            assert all(
                set(log) == {"id", "completedAt", "model", "usage", "status", "cost"}
                for log in snapshot["logs"]
            )
            write("revokeKey", user="dev", id=row["id"])
            activity(row, status=403)
        print("Personal activity and same-name budget isolation verified")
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
        audit = "/api/audit"
        assert request(port, "/api/runtime", **auth("auditor"))["ui"]["access"]["audit"]
        request(port, audit, status=403, **auth("reader"))
        request(port, audit, status=403, **auth("exporter"))
        request(port, audit + "/export", status=403, **auth("auditor"))
        request(port, audit + "/export", status=403, **auth("dev"))
        request(port, audit, "DELETE", status=405, **auth("platform-admin"))
        request(
            port,
            "/api/config/raw",
            "POST",
            "prompt-secret-marker",
            status=403,
            **{"If-Match": "99999"},
            **auth("dev"),
        )
        write(
            "issueKey",
            user="reader",
            name="token-secret-marker",
            scope=scope("reader"),
            status=403,
        )
        filters = "?resource=llm.apiKey&organization=a&workspace=same"
        events = request(port, audit + filters, **auth("auditor"))["events"]
        assert any(
            e["action"] == "issueKey"
            and e["status"] == 200
            and e["actor"] == "dev"
            and e["generation"] == result["generation"]
            and e["resourceId"] == kid
            for e in events
        )
        assert any(
            e["action"] == "revokeKey" and e["status"] == 403 and e["actor"] == "other"
            for e in events
        )
        assert all(
            e["workspace"] == "same" and e["organization"] == "a" and e["id"]
            for e in events
        )
        first = request(port, audit + filters + "&limit=1", **auth("auditor"))
        page = request(
            port, audit + filters + "&before=" + first["next"], **auth("auditor")
        )
        assert first["events"] + page["events"] == events
        actor_events = request(port, audit + "?actor=reader&from=0", **auth("auditor"))[
            "events"
        ]
        assert actor_events and all(e["actor"] == "reader" for e in actor_events)
        assert not request(port, audit + "?to=1", **auth("auditor"))["events"]
        request(port, audit + "?from=100&to=1", status=400, **auth("auditor"))
        before_export = request(port, audit, **auth("auditor"))
        trace = request(port, audit + "/export", **auth("exporter"))
        assert trace == before_export and all(e["status"] for e in trace["events"])
        assert "private-marker" not in json.dumps(trace)
        assert all(
            value not in json.dumps(trace)
            for value in (
                key,
                "prompt-secret-marker",
                "token-secret-marker",
                "Bearer ",
                "keyHash",
            )
        )
        assert any(
            e["status"] == 403
            and e["resource"] == "/api/config/raw"
            and e["action"] == "POST"
            and e["generation"] is None
            and e["actor"] == "dev"
            for e in trace["events"]
        )
        assert request(r.admin, audit + filters)["events"] == events
        print(
            "Audit grants, denied writes, filters, redaction and cross-replica reads verified",
            flush=True,
        )
        write("removeBinding", user="owner", scope=scope("dev"), status=422)
        bind("dev", "viewer", models=[])
        write("issueKey", user="dev", scope=scope("dev"), name="fail", status=403)
        history = request(
            port, audit + "?resource=membership&organization=a", **auth("auditor")
        )["events"]
        assert any(
            "developer → viewer" in e["summary"] and "grants changed" in e["summary"]
            for e in history
        )
        assert any(
            e["action"] == "removeBinding"
            and e["actor"] == "owner"
            and e["target"] == "dev"
            and e["summary"] == "Direct role Developer → none"
            and e["status"] == 200
            for e in history
        )
        assert w.models(key) == []
        eventually(lambda: r.generation() == w.generation())
        assert r.models(key) == []
        request(r.admin, endpoint, "PUT", {"action": "removeUser", "id": "dev"}, 403)
        assert w.file.read_text() == w.baseline
        # A bulk enrollment must not update an existing person's name or grants.
        people = [
            {"id": "joiner", "name": "New staff"},
            {"id": "colleague", "name": "Another"},
        ]
        group = {
            "organization": "a",
            "workspace": "same",
            "role": "developer",
            "allowedModels": ["team/fast"],
        }
        before = get()["generation"]
        write("onboard", users=people, user="owner", status=403, **group)
        write("onboard", users=people + [people[0]], status=422, **group)
        write("onboard", users=people, stale=True, status=412, **group)
        assert get()["generation"] == before and not get("joiner")["bindings"]
        assert write("onboard", users=people, **group)["generation"] == before + 1
        group["organization"] = "b"
        write("onboard", users=people[:1], **group)
        first, second = [
            write("issueKey", user="joiner", scope=scope("joiner", org), name="test")[
                "key"
            ]
            for org in ("a", "b")
        ]
        retained = write(
            "issueKey", user="colleague", scope=scope("colleague"), name="control"
        )["key"]
        enrolled = [
            event
            for event in request(port, audit, **auth("auditor"))["events"]
            if event["action"] == "onboard"
            and event["organization"] == "a"
            and event["status"] == 200
        ]
        assert {e["target"] for e in enrolled} == {"joiner", "colleague"}
        assert len({e["requestId"] for e in enrolled}) == 1
        write("suspendUser", id="joiner", user="owner", status=403)
        write("suspendUser", id="platform-admin", status=403)
        old_session = auth("joiner")
        assert len(request(port, endpoint, **old_session)["bindings"]) == 2
        disabled = write("suspendUser", id="joiner")
        assert write("suspendUser", id="joiner")["generation"] == disabled["generation"]
        request(port, endpoint, status=403, **old_session)
        write("issueKey", scope=scope("joiner"), name="fail", status=403)
        eventually(lambda: r.generation() == w.generation())
        assert w.models(first) == r.models(second) == []
        suspended = get()["generation"]
        request(
            port,
            KEYS + WAIT,
            "PUT",
            {
                "resources": [
                    {"value": {"scope": scope(u)}} for u in ["colleague", "joiner"]
                ]
            },
            403,
            **auth("platform-admin"),
        )
        existing = next(
            row
            for row in request(w.admin, KEYS)["resources"]
            if row["value"]["scope"] == scope("joiner")
        )
        request(
            port,
            KEYS + "/" + existing["id"] + WAIT,
            "PUT",
            {"value": {"scope": scope("joiner"), "metadata": {"name": "changed"}}},
            403,
            **auth("platform-admin"),
            **{"If-Match": str(existing["revision"])},
        )
        assert get()["generation"] == suspended
        resumed = write("resumeUser", id="joiner")
        time.sleep(1.05)  # Issue a new JWT after the inclusive, second-resolution cutoff.
        assert write("resumeUser", id="joiner")["generation"] == resumed["generation"]
        request(port, endpoint, status=403, **old_session)
        assert len(get("joiner")["bindings"]) == 2
        assert w.models(first) == w.models(second) == ["team/fast"]
        write("offboardUser", id="joiner", user="joiner", status=403)
        write("offboardUser", id="joiner", stale=True, status=412)
        before = get()["generation"]
        assert write("offboardUser", id="joiner")["generation"] == before + 1
        eventually(lambda: r.generation() == w.generation())
        for node in (w, r):
            node.models(first, 401)
            node.models(second, 401)
            assert node.models(retained) == ["team/fast"]
        request(port, "/api/runtime", status=403, **auth("joiner"))
        state = get()
        assert all(
            "joiner" not in o["admins"] + o["members"] for o in state["organizations"]
        )
        assert all(
            b["scope"]["user"] != "joiner" for b in state["bindings"] + state["keys"]
        )
        assert any(
            e["action"] == "offboardUser"
            and e["status"] == 200
            and e["target"] == "joiner"
            for e in request(port, audit, **auth("auditor"))["events"]
        )
        (checklist,) = state["exits"]
        assert checklist["user"] == "joiner" and not get("owner")["exits"]
        write("confirmExit", user="owner", value=checklist, status=403)
        write("confirmExit", value=dict(checklist, idp=True))
        write("resumeUser", id="joiner", status=403)
        write("confirmExit", value=dict(checklist, idp=True, policies=True, kubernetes=True))
        assert not get()["exits"]
        write("revokeKey", user="colleague", id=get("colleague")["keys"][0]["id"])
        print(
            "Atomic enrollment, suspension, cross-organization offboarding and audit verified"
        )
    with w.running(binary):
        request(port, endpoint, status=403, **auth("joiner"))
        (personal,) = get("dev")["keys"]
        assert personal["activity"] and not personal["revoke"]
        write("revokeKey", user="dev", id=kid, status=403)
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
                issued = write("issueKey", scope=scope("dev", "b"), name="retained")
                write("offboardUser", id="dev", status=422)
                assert get()["generation"] == issued["generation"]
                assert w.models(issued["key"]) == ["team/fast"]
                write("suspendUser", id="dev")
                assert w.models("local-test-only") == w.models(issued["key"]) == []
                write("resumeUser", id="dev")
                time.sleep(1.05)  # Issue a new JWT after the inclusive, second-resolution cutoff.
                assert w.models("local-test-only") == ["team/fast"]
                write("revokeKey", id=get("dev")["keys"][0]["id"])
                print(
                    "File key blocked partial offboarding, suspension retained both keys"
                )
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
