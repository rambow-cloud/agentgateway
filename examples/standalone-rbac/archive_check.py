"""Verify the archive protocol with real TLS, an isolated PG store and signed users."""

import hashlib
import os
import ssl
import subprocess
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import ClassVar

import psycopg
from fleet_check import port
from verify import Gateway, eventually, request
from verify_archive import verify


def sha(body):
    return hashlib.sha256(body).hexdigest()


class ObjectStore(BaseHTTPRequestHandler):
    objects: ClassVar[dict[str, bytes]] = {}
    posts: ClassVar[list[bytes]] = []
    fail = True

    def log_message(self, *args):
        pass

    def finish_request(self, code, body=b""):
        self.send_response(code)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_PUT(self):
        assert self.headers["Authorization"] == "Bearer object-secret"
        assert self.headers["If-None-Match"] == "*"
        data = self.rfile.read(int(self.headers["Content-Length"]))
        if self.path in self.objects:
            assert self.objects[self.path] == data
            return self.finish_request(412)
        self.objects[self.path] = data
        # Simulate a lost acknowledgement after durable storage.
        self.finish_request(503 if self.fail else 201)

    def do_GET(self):
        assert self.headers["Authorization"] == "Bearer object-secret"
        if self.path not in self.objects:
            return self.finish_request(404)
        self.finish_request(200, self.objects[self.path])

    def do_POST(self):
        assert self.headers["Authorization"] == "Bearer siem-secret"
        data = self.rfile.read(int(self.headers["Content-Length"]))
        assert self.headers["Idempotency-Key"] == sha(data)
        self.posts.append(data)
        self.finish_request(503 if self.fail else 204)


def check(tmp, binary, issuer, jwks, auth):
    folder = Path(tmp)
    key, crt = folder / "key.pem", folder / "cert.pem"
    subprocess.run(
        [
            "openssl",
            "req",
            "-new",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-nodes",
            "-days",
            "1",
            "-subj",
            "/CN=localhost",
            "-addext",
            "subjectAltName=IP:127.0.0.1",
            "-addext",
            "basicConstraints=critical,CA:FALSE",
            "-keyout",
            key,
            "-out",
            crt,
        ],
        stderr=subprocess.DEVNULL,
        check=True,
    )
    server = ThreadingHTTPServer(("127.0.0.1", 0), ObjectStore)
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(crt, key)
    server.socket = ctx.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    base = f"https://127.0.0.1:{server.server_port}"
    api = port()
    (folder / "object").write_text("object-secret")
    (folder / "siem").write_text("siem-secret")
    config = (
        Path(__file__)
        .with_name("config.yaml")
        .read_text()
        .replace(
            "  rbac:",
            f"""  auditArchive:
    caFile: {crt}
    targets:
    - organization: a
      retentionDays: 10
      objects: {base}/objects
      siem: {base}/siem
      objectTokenFile: {folder}/object
      siemTokenFile: {folder}/siem
  rbac:
    policies:
    - name: audit-retention
      subjects: [{{user: custodian}}]
      grants: [{{resource: audit, access: view}},{{resource: audit, access: delete}}]
    - name: audit-reader
      subjects: [{{user: auditor}}]
      grants: [{{resource: audit, access: view}}]""",
        )
        + f"""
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
    )
    w = Gateway(tmp, False, config)
    r = Gateway(tmp, True, config.split("gateways:")[0])
    db = psycopg.connect(os.environ["AGW_TEST_TENANT_DATABASE_URL"], autocommit=True)
    route = "/api/audit/archive"

    def info():
        return request(api, route, **auth("auditor"))[0]

    def change(action, actor="custodian", status=200, state=None):
        state = state or info()
        return request(
            api,
            route,
            "POST",
            {
                "action": action,
                "organization": "a",
                "revision": state["revision"],
                "candidate": state["candidate"],
            },
            status,
            **auth(actor),
        )

    def emit(org, days=11, trust=issuer, status=200):
        uid = str(uuid.uuid4())
        db.execute(
            """INSERT INTO agw_audit(id,issuer,request_id,occurred_ms,actor,origin,action,resource,organization,status)
          VALUES(%s,%s,%s,%s,'operator','idp','change','workspace',%s,%s)""",
            (uid, trust, uid, int(time.time() * 1000) - days * 86400000, org, status),
        )
        return uid

    def exists(uid):
        return db.execute(
            "SELECT count(*) FROM agw_audit WHERE id=%s", (uid,)
        ).fetchone()[0]

    try:
        with w.running(binary), r.running(binary):
            assert info()["head"] == 0
            conflict = folder / "conflicting.yaml"
            conflict.write_text(
                r.baseline.replace("retentionDays: 10", "retentionDays: 1")
            )
            rejected = subprocess.run(
                [binary, "-f", str(conflict)],
                env=r.env,
                check=False,
                timeout=15,
                capture_output=True,
            )
            assert (
                rejected.returncode != 0
                and b"retention mismatch" in rejected.stderr + rejected.stdout
            )
            request(api, route, status=403, **auth("alice"))
            change("purge", "auditor", 403)
            change("purge", "platform-admin", 403)
            change("hold", "custodian", 403)
            foreign = [emit("b"), emit("a", trust="another"), emit("a", status=0)]
            old = emit("a")
            eventually(lambda: info()["failures"] and ObjectStore.objects)
            change("hold", "platform-admin")
            eventually(lambda: len(ObjectStore.posts) >= 1)
            assert info()["held"] and info()["pending"]
            change("purge", status=409)
            ObjectStore.fail = False
            eventually(lambda: info()["expired"] == 1)
            change("purge", status=409)
            assert exists(old)
            assert ObjectStore.posts[0] == ObjectStore.posts[1]
            path, data = next(iter(ObjectStore.objects.items()))
            assert not any(
                x.encode() in data for x in [*foreign, "object-secret", "siem-secret"]
            )
            assert old.encode() in data
            stale = info()
            change("release", "platform-admin")
            change("hold", "platform-admin")
            change("release", "platform-admin", 409, stale)
            assert info()["held"]
            change("release", "platform-admin")
            pending = info()
            del ObjectStore.objects[path]
            change("purge", status=503)
            ObjectStore.objects[path] = data + b"corrupt"
            change("purge", status=503)
            assert exists(old)
            ObjectStore.objects[path] = data
            assert change("purge")["removed"] == 1
            change("purge", status=409, state=pending)
            assert not exists(old) and all(exists(x) for x in foreign)
            fresh = emit("a", 0)
            eventually(
                lambda: (
                    any(fresh.encode() in d for d in ObjectStore.posts)
                    and not info()["pending"]
                )
            )
            change("purge", status=409)
            assert exists(fresh)
            eventually(lambda: not info()["pending"])
            state = info()
            for path, data in ObjectStore.objects.items():
                (folder / Path(path).name).write_bytes(data)
            assert verify(folder, issuer, "a", state["head"], state["digest"]) > 1
            first = folder / f"{1:020}.json"
            first.write_bytes(first.read_bytes() + b" ")
            try:
                verify(folder, issuer, "a", state["head"], state["digest"])
            except ValueError:
                pass
            else:
                raise AssertionError("Corrupt chain accepted")
            print(
                "Verified HTTPS, conditional writes, SIEM replay, failure status, partition isolation, hold, retention and object corruption"
            )
    finally:
        server.shutdown()
        server.server_close()
        db.close()
