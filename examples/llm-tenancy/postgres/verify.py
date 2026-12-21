"""Exercise a writer and a read-only gateway against a disposable PostgreSQL database."""

import json
import os
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.request
from contextlib import contextmanager
from pathlib import Path

KEYS = "/api/config/resources/llm.apiKey"
WAIT = "?waitForReload=true"
BASE = Path(__file__).with_name("config.yaml").read_text()


def request(port, path, method="GET", body=None, status=200, **headers):
    if body is not None:
        if isinstance(body, str):
            headers["Content-Type"] = "application/yaml"
        else:
            headers["Content-Type"] = "application/json"
            body = json.dumps(body)
        body = body.encode()
    req = urllib.request.Request(f"http://127.0.0.1:{port}{path}", body, headers, method=method)
    try:
        response = urllib.request.urlopen(req, timeout=35)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        assert response.status == status, (method, path, response.status, status)
        if status == 200:
            return json.load(response)


def eventually(check):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        try:
            if check():
                return
        except urllib.error.URLError:
            pass
        time.sleep(0.1)
    raise AssertionError("Gateway did not reach the expected state")


class Gateway:
    def __init__(self, directory, reader, base=BASE):
        self.reader = reader
        self.file = Path(directory) / ("reader.yaml" if reader else "writer.yaml")
        sockets = [socket.socket() for _ in range(4)]
        for sock in sockets:
            sock.bind(("127.0.0.1", 0))
        self.admin, self.llm, stats, readiness = [sock.getsockname()[1] for sock in sockets]
        for sock in sockets:
            sock.close()
        self.env = dict(
            os.environ,
            DATABASE_URL=os.environ["AGW_TEST_TENANT_DATABASE_URL"],
            OPENAI_API_KEY="unused",
            ADMIN_ADDR=f"127.0.0.1:{self.admin}",
            STATS_ADDR=f"127.0.0.1:{stats}",
            READINESS_ADDR=f"127.0.0.1:{readiness}",
            ADMIN_UI_ENABLED="true",
            UI_FILE_READ_ONLY="true",
            UI_READ_ONLY=str(reader).lower(),
        )
        self.baseline = base.replace("port: 4000", f"port: {self.llm}")
        if reader:
            self.file.symlink_to(Path("..data") / self.file.name)
            self.project(self.baseline)
        else:
            self.file.write_text(self.baseline)

    def project(self, content):
        """Simulate a kubelet switching the ..data symlink of a projected volume."""
        parent = self.file.parent
        data = parent / "..data"
        previous = data.resolve() if data.exists() else None
        version = Path(tempfile.mkdtemp(dir=parent, prefix=".."))
        (version / self.file.name).write_text(content)
        temp = parent / "..data_tmp"
        temp.symlink_to(version.name)
        temp.replace(data)
        if previous:
            (previous / self.file.name).unlink()
            previous.rmdir()

    @contextmanager
    def running(self, binary):
        proc = subprocess.Popen(
            [binary, "-f", str(self.file)], env=self.env, stdout=subprocess.DEVNULL
        )
        try:

            def ready():
                assert proc.poll() is None, "Gateway exited during startup"
                return self.reload()["synchronized"]

            eventually(ready)
            ui = request(self.admin, "/api/runtime")["ui"]
            assert ui["configStoreMode"] == "hybrid"
            assert ui["configReadOnly"] == self.reader and ui["fileReadOnly"]
            yield
        finally:
            proc.terminate()
            try:
                proc.wait(8)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()

    def reload(self):
        return request(self.admin, "/api/runtime")["configReload"]

    def generation(self):
        return self.reload()["appliedDatabaseGeneration"]

    def models(self, key, status=200):
        result = request(self.llm, "/v1/models", status=status, Authorization=f"Bearer {key}")
        if result:
            return sorted(row["id"] for row in result["data"])


def verify(writer, reader, binary):
    with writer.running(binary), reader.running(binary):
        assert not request(writer.admin, KEYS)["resources"], "Use an empty test database"
        before = writer.generation()
        assert before == reader.generation()
        for path, body in [("/api/config", {}), ("/api/config/raw", "{}")]:
            request(writer.admin, path, "POST", body, 403)
        request(
            writer.admin,
            "/api/config/resources/llm.policy/tenancy",
            "PUT",
            {"value": {"organizations": []}},
            409,
        )
        scope = {"organization": "acme", "workspace": "engineering", "user": "alice"}
        payload = {"resources": [{"value": {"scope": scope}}]}
        request(reader.admin, KEYS, "PUT", payload, 403)
        created = request(writer.admin, KEYS + WAIT, "PUT", payload, **{"If-None-Match": "*"})[
            "resources"
        ][0]
        key = created["value"]["key"]
        path = KEYS + "/" + created["id"]
        first = writer.generation()
        assert first > before
        eventually(lambda: reader.generation() == first)
        (row,) = request(reader.admin, KEYS)["resources"]
        assert row["source"] == "database" and "key" not in row["value"]
        assert "keyHash" in row["value"]
        assert reader.models(key) == writer.models(key) == ["team/fast", "team/large"]
        print("Baseline protected, scoped key visible on both replicas")

        # Changes to the projected baseline do not increment the DB generation.
        reader.project(reader.baseline.replace('["team/fast", "team/large"]', '["team/large"]'))
        eventually(lambda: reader.models(key) == ["team/large"])
        assert reader.generation() == first
        reader.project(reader.baseline)
        eventually(lambda: reader.models(key) == ["team/fast", "team/large"])
        print("Two ConfigMap-style projections reloaded without losing the database overlay")

        # A bad file on one replica must not advance its applied database generation.
        reader.project(reader.baseline.replace("id: alice", "id: missing"))
        eventually(lambda: not reader.reload()["synchronized"])
        match = {"If-Match": str(row["revision"])}
        row["value"]["allowedModels"] = ["team/fast"]
        updated = request(writer.admin, path + WAIT, "PUT", {"value": row["value"]}, **match)
        request(writer.admin, path, "DELETE", status=412, **match)
        second = writer.generation()
        assert second > first and reader.generation() == first
        assert writer.models(key) == ["team/fast"]
        reader.project(reader.baseline)
        eventually(lambda: reader.generation() == second)
        assert reader.reload()["synchronized"] and reader.models(key) == ["team/fast"]
        assert writer.file.read_text() == writer.baseline
        print("Stale edit rejected, failed reload recovered and permissions converged")

    with writer.running(binary), reader.running(binary):
        assert reader.models(key) == ["team/fast"]
        revision = updated["resources"][0]["revision"]
        request(writer.admin, path + WAIT, "DELETE", **{"If-Match": str(revision)})
        final = writer.generation()
        assert final > second
        eventually(lambda: reader.generation() == final)
        for gateway in [writer, reader]:
            gateway.models(key, 401)
        print("Restart preserved the grant, revocation reached both replicas")


if __name__ == "__main__":
    if not os.environ.get("AGW_TEST_TENANT_DATABASE_URL", "").startswith(
        ("postgres://", "postgresql://")
    ):
        raise SystemExit("Set AGW_TEST_TENANT_DATABASE_URL to a disposable PostgreSQL database")
    with tempfile.TemporaryDirectory() as directory:
        verify(
            Gateway(directory, False),
            Gateway(directory, True),
            os.environ.get("AGENTGATEWAY_BIN", "target/debug/agentgateway"),
        )
