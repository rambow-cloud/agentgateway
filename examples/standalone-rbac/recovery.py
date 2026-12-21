"""Exercise an isolated PostgreSQL cluster. Never connects to a supplied database."""

import os
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path

# Share only the two-process harness. Use a new private database and listener.
sys.path.insert(
    0, str(Path(__file__).resolve().parents[1] / "llm-tenancy" / "postgres")
)
from verify import WAIT, Gateway, eventually, request

ACCESS = "/api/config/access"
BASE = Path(__file__).with_name("config.yaml").read_text()
BINARY = os.environ.get("AGENTGATEWAY_BIN", "target/debug/agentgateway")
PREVIOUS = os.environ["AGENTGATEWAY_PREVIOUS_BIN"]


def run(cluster):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    data = cluster / "data"
    backup = cluster / "backup"
    password = secrets.token_hex(24)
    pwfile = cluster / "pw"
    pwfile.write_text(password)
    subprocess.run(
        [
            "initdb",
            "--no-locale",
            "-E",
            "UTF8",
            "-U",
            "tester",
            "-D",
            str(data),
            "--auth=scram-sha-256",
            f"--pwfile={pwfile}",
        ],
        check=True,
        stdout=subprocess.DEVNULL,
    )
    pwfile.unlink()
    os.environ["AGW_TEST_TENANT_DATABASE_URL"] = (
        f"postgresql://tester:{password}@127.0.0.1:{port}/postgres"
    )
    w = Gateway(cluster, False, BASE)
    r = Gateway(cluster, True, BASE)

    def control(*args):
        subprocess.run(
            ["pg_ctl", "-w", "-D", str(data), *args],
            check=True,
            timeout=65,
            stdout=subprocess.DEVNULL,
        )

    def start():
        control(
            "start",
            "-l",
            str(cluster / "pg.log"),
            "-o",
            f"-h 127.0.0.1 -k '' -p {port}",
        )

    def stop():
        control("stop", "-m", "fast")

    def directory(gateway):
        return request(gateway.admin, ACCESS)

    def write(action, **fields):
        generation = directory(w)["generation"]
        return request(
            w.admin,
            ACCESS + WAIT,
            "PUT",
            dict(action=action, **fields),
            **{"If-Match": str(generation)},
        )

    start()
    try:
        with w.running(PREVIOUS):
            assert directory(w)["principal"]["platformAdmin"]
            write("saveUser", value={"id": "alice", "name": "Alice"})
            write(
                "saveOrganization",
                value={
                    "id": "north",
                    "name": "North",
                    "allowedModels": ["team/*"],
                    "admins": [],
                    "members": ["alice"],
                },
            )
            write(
                "saveWorkspace",
                value={
                    "id": "ops",
                    "organization": "north",
                    "name": "Ops",
                    "allowedModels": ["team/fast"],
                },
            )
            scope = {"organization": "north", "workspace": "ops", "user": "alice"}
            grant = {
                "scope": scope,
                "role": "developer",
                "allowedModels": ["team/fast"],
            }
            write("saveBinding", value=grant)
            key = write("issueKey", scope=scope, name="Recovery")["key"]
            assert w.models(key) == ["team/fast"]
            generation = w.generation()
        with w.running(BINARY), r.running(BINARY):
            assert generation == w.generation() == r.generation()
            assert r.models(key) == ["team/fast"]
            # Rotate immediately after observing rejection to exercise re-arming.
            for _ in range(3):
                r.project(r.baseline.replace("mode: strict", "mode: permissive"))
                eventually(lambda: not r.reload()["synchronized"])
                assert r.models(key) == ["team/fast"]
                r.project(r.baseline)
                eventually(lambda: r.reload()["synchronized"])
            print("Upgrade and baseline rejection retained the previous grant")
            stop()
            started = time.monotonic()
            try:
                for gateway in [w, r]:
                    assert gateway.models(key) == ["team/fast"]
            finally:
                start()
            eventually(lambda: directory(w)["generation"] == generation)
            grant.update(role="viewer", allowedModels=[])
            saved = write("saveBinding", value=grant)
            eventually(lambda: r.generation() == saved["generation"])
            assert w.models(key) == r.models(key) == []
            assert directory(r)["bindings"] == [grant]
            print(
                f"Database outage retained service. Reconnected and applied revocation in {time.monotonic() - started:.2f}s"
            )
            expected = directory(w)
            expected_reader = directory(r)
            events = request(w.admin, "/api/audit")["events"]
            assert any(
                e["action"] == "saveBinding" and e["generation"] == saved["generation"]
                for e in events
            )
        stop()
        # A physical snapshot requires a cleanly stopped, complete cluster.
        shutil.copytree(data, backup)
        start()
        with w.running(PREVIOUS):
            assert directory(w)["bindings"] == [grant] and w.models(key) == []
        with w.running(BINARY):
            assert request(w.admin, "/api/audit")["events"] == events
            write("saveUser", value={"id": "after", "name": "Post-backup"})
        stop()
        started = time.monotonic()
        data.rename(cluster / "post-backup")
        shutil.copytree(backup, data)
        start()
        with w.running(BINARY), r.running(BINARY):
            assert directory(w) == expected
            assert directory(r) == expected_reader
            assert w.models(key) == r.models(key) == []
            assert request(r.admin, "/api/audit")["events"] == events
            print(
                f"Rollback and cold restore verified in {time.monotonic() - started:.2f}s. Exactly one post-backup change excluded."
            )
    finally:
        if (data / "postmaster.pid").exists():
            stop()


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as directory:
        run(Path(directory))
