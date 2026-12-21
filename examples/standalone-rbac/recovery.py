"""Exercise an isolated PostgreSQL cluster. Never connects to a supplied database."""

import argparse
import hashlib
import json
import os
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
from datetime import UTC, datetime
from decimal import Decimal
from http.server import ThreadingHTTPServer
from pathlib import Path

# Share only the two-process harness. Use a new private database and listener.
sys.path.insert(
    0, str(Path(__file__).resolve().parents[1] / "llm-tenancy" / "postgres")
)
from usage_check import Model
from verify import WAIT, Gateway, eventually, request

ACCESS = "/api/config/access"
BASE = Path(__file__).with_name("config.yaml").read_text()
BINARY = os.environ.get("AGENTGATEWAY_BIN", "target/debug/agentgateway")
PREVIOUS = os.environ.get("AGENTGATEWAY_PREVIOUS_BIN")


def fingerprint(binary):
    with open(shutil.which(binary) or binary, "rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def build(node, previous=False):
    runtime = request(node.admin, "/api/runtime")
    ui = runtime["ui"]
    if previous:
        assert "metering" not in ui and "auditArchive" not in ui, (
            "Expected the pre-audit gateway"
        )
    else:
        assert ui["metering"] and "auditArchive" in ui
    return runtime["build"]


def run(cluster, service, args):
    if not args.load_seconds and not PREVIOUS:
        sys.exit("Set AGENTGATEWAY_PREVIOUS_BIN for the upgrade drill")
    current = fingerprint(BINARY)
    if not args.load_seconds:
        old = fingerprint(PREVIOUS)
        assert old != current, "Upgrade requires two different gateway builds"
        print(f"Gateway SHA-256 before {old}, after {current}")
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
    base = BASE.replace(
        'apiKey: "${OPENAI_API_KEY}"',
        f"baseUrl: http://127.0.0.1:{service.server_port}/v1",
    ).replace(
        "  rbac:",
        """  metering:
    gateway: "${NODE}"
    outbox: "${OUTBOX}"
    priceVersion: restore
  rbac:""",
    )
    if args.load_seconds:
        base = base.replace(
            "  rbac:",
            """    budgets:
    - name: personal
      subject: {organization: north, user: alice}
      limit: {unit: Tokens, amount: 1000000000}
      reserve: 10
      timeZone: UTC
      onBudgetExceeded: Block
  rbac:""",
        )
    period = datetime.now(UTC).strftime("%Y-%m")

    def statement(node, organization):
        return request(
            node.admin, f"/api/accounting?organization={organization}&period={period}"
        )["statement"]

    def call(node, token, model, status=200):
        result = request(
            node.llm,
            "/v1/chat/completions",
            "POST",
            {"model": model, "messages": [{"role": "user", "content": "recovery"}]},
            status,
            Authorization=f"Bearer {token}",
        )
        if status == 200:
            assert result["usage"]["total_tokens"] == 10

    def settled(org, tokens):
        eventually(lambda: statement(w, org)["totals"]["tokens"] == str(tokens))
        assert Decimal(statement(w, org)["totals"]["supplier"]) > 0

    def spooled(scope):
        # Ignore empty events generated before reaching the provider.
        events = {}
        for name in ("east", "west"):
            for file in (cluster / name).glob("*.usage"):
                event = json.loads(file.read_bytes())
                if not event["attempts"] or event["scope"] != scope:
                    continue
                assert event["gateway"] == name and file.stem == event["id"]
                assert [a["tokens"] for a in event["attempts"]] == [10]
                assert event["id"] not in events
                events[event["id"]] = name
        return events

    def capture(scope):
        eventually(lambda: sorted(spooled(scope).values()) == ["east", "west"])
        return spooled(scope)

    def billed(report):
        return {line["id"]: line["gateway"] for line in report["lines"]}

    def drained():
        return not any(cluster.glob("*/*.usage"))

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

    def provision(org, user, model):
        write("saveUser", value={"id": user, "name": user.title()})
        write(
            "saveOrganization",
            value={
                "id": org,
                "name": org.title(),
                "allowedModels": ["team/*"],
                "admins": [],
                "members": [user],
            },
        )
        write(
            "saveWorkspace",
            value={
                "id": "ops",
                "organization": org,
                "name": "Ops",
                "allowedModels": [model],
            },
        )
        scope = {"organization": org, "workspace": "ops", "user": user}
        grant = {"scope": scope, "role": "developer", "allowedModels": [model]}
        write("saveBinding", value=grant)
        return grant, write("issueKey", scope=scope, name="Recovery")["key"]

    start()
    try:
        if not args.load_seconds:
            previous = cluster / "previous"
            previous.mkdir()
            legacy = w = Gateway(previous, False, BASE)
            with legacy.running(PREVIOUS):
                old_build = build(legacy, previous=True)
                assert directory(legacy)["principal"]["platformAdmin"]
                grant, key = provision("north", "alice", "team/fast")
                assert legacy.models(key) == ["team/fast"]
                generation = legacy.generation()

        w = Gateway(cluster, False, base)
        r = Gateway(cluster, True, base)
        for node, name in [(w, "east"), (r, "west")]:
            node.env.update(NODE=name, OUTBOX=str(cluster / name))

        with w.running(BINARY), r.running(BINARY):
            if args.load_seconds:
                from load_check import measure

                grant, key = provision("north", "alice", "team/fast")
                second = write("issueKey", scope=grant["scope"], name="Load")["key"]
                eventually(lambda: w.generation() == r.generation())
                r.models("invalid", 401)
                return measure(
                    args,
                    current,
                    drained,
                    period,
                    [
                        lambda: call(w, key, "team/fast"),
                        lambda: call(r, second, "team/fast"),
                    ],
                )
            new_build = build(w)
            assert build(r) == new_build
            assert request(w.admin, "/api/audit")["events"] == [], (
                "Expected pre-audit writes"
            )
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
            other, south = provision("south", "bob", "team/large")
            generation = w.generation()
            eventually(lambda: r.generation() == generation)
            assert r.models(south) == ["team/large"]
            call(w, key, "team/large", 403)
            call(r, south, "team/fast", 403)
            call(w, key, "team/fast")
            call(r, south, "team/large")
            call(r, key, "team/fast")
            settled("north", 20)
            settled("south", 10)
            eventually(drained)
            recorded = {org: billed(statement(w, org)) for org in ("north", "south")}
            costs = {
                org: Decimal(statement(w, org)["totals"]["supplier"]) / count
                for org, count in [("north", 2), ("south", 1)]
            }
            stop()
            started = time.monotonic()
            try:
                for node in [w, r]:
                    assert node.models(key) == ["team/fast"]
                    call(node, key, "team/fast")
                    call(node, south, "team/fast", 403)
                north_ids = capture(grant["scope"])
                assert not spooled(other["scope"])
                # Keep the server offline across multiple delivery retries.
                time.sleep(4)
                for node in [w, r]:
                    call(node, south, "team/large")
                    call(node, key, "team/large", 403)
                south_ids = capture(other["scope"])
                assert spooled(grant["scope"]) == north_ids
                assert north_ids.keys().isdisjoint(south_ids)
                recorded["north"].update(north_ids)
                recorded["south"].update(south_ids)
                offline = time.monotonic() - started
            finally:
                start()
            eventually(lambda: directory(w)["generation"] == generation)
            settled("north", 40)
            settled("south", 30)
            eventually(drained)
            grant.update(role="viewer", allowedModels=[])
            saved = write("saveBinding", value=grant)
            eventually(lambda: r.generation() == saved["generation"])
            assert w.models(key) == r.models(key) == []
            assert (
                grant in directory(r)["bindings"] and other in directory(r)["bindings"]
            )
            print(
                f"Database down for {offline:.2f}s. Both replicas served, replayed and applied revocation in {time.monotonic() - started:.2f}s from outage"
            )
            expected = directory(w)
            expected_reader = directory(r)
            events = request(w.admin, "/api/audit")["events"]
            assert any(
                e["action"] == "saveBinding" and e["generation"] == saved["generation"]
                for e in events
            )
            reports = {org: statement(w, org) for org in ("north", "south")}
            for org, count in [("north", 4), ("south", 3)]:
                report = reports[org]
                assert report["organization"] == org
                assert set(report["groups"]["gateway"]) == {"east", "west"}
                assert len(report["lines"]) == len(recorded[org]) == count
                assert billed(report) == recorded[org], (
                    f"Replayed charges differ for {org}"
                )
                assert all(
                    line["workspace"] == "ops" and line["tokens"] == 10
                    for line in report["lines"]
                )
                assert Decimal(report["totals"]["supplier"]) == costs[org] * count
                print(org, report["totals"])
        stop()
        point = time.monotonic()
        # A physical snapshot requires a cleanly stopped, complete cluster.
        shutil.copytree(data, backup)
        start()
        with legacy.running(PREVIOUS):
            assert build(legacy, previous=True) == old_build
            assert directory(legacy)["bindings"] == expected["bindings"]
            assert legacy.models(key) == [] and legacy.models(south) == ["team/large"]
            assert legacy.generation() == saved["generation"]
        with w.running(BINARY):
            assert build(w) == new_build
            assert request(w.admin, "/api/audit")["events"] == events
            write("saveUser", value={"id": "after", "name": "Post-backup"})
            assert w.generation() == saved["generation"] + 1
            call(w, south, "team/large")
            settled("south", 40)
            eventually(drained)
        failure = time.monotonic()
        stop()
        data.rename(cluster / "post-backup")
        shutil.copytree(backup, data)
        start()
        with w.running(BINARY), r.running(BINARY):
            assert build(w) == build(r) == new_build
            assert directory(w) == expected
            assert directory(r) == expected_reader
            assert w.generation() == r.generation() == saved["generation"]
            assert request(r.admin, "/api/audit")["events"] == events
            for node in [w, r]:
                for org, report in reports.items():
                    assert statement(node, org) == report
            for node in [w, r]:
                assert node.models(key) == [] and node.models(south) == ["team/large"]
                call(node, key, "team/fast", 403)
                call(node, south, "team/fast", 403)
                call(node, south, "team/large")
            settled("south", 50)
            settled("north", 40)
            print(
                f"Rollback and restore verified at generation {saved['generation']}. RTO {time.monotonic() - failure:.2f}s, recovery point age (RPO) {failure - point:.2f}s. Excluded one post-backup user change and one 10-token call."
            )
    finally:
        if (data / "postmaster.pid").exists():
            stop()


if __name__ == "__main__":
    if not __debug__:
        sys.exit("Recovery checks require Python assertions")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--load-seconds",
        type=int,
        default=0,
        help="Run the load drill instead of the upgrade drill",
    )
    parser.add_argument("--clients", type=int, default=4)
    parser.add_argument("--max-drain-seconds", type=int, default=15)
    parser.add_argument("--max-p95-ms", type=int, default=300)
    parser.add_argument("--min-rps", type=int, default=10)
    args = parser.parse_args()
    if (
        args.load_seconds < 0
        or not 2 <= args.clients <= 128
        or min(args.max_p95_ms, args.min_rps, args.max_drain_seconds) <= 0
    ):
        parser.error("Expected positive SLOs, nonnegative duration and 2–128 clients")
    Model.pause.set()
    with (
        tempfile.TemporaryDirectory() as directory,
        ThreadingHTTPServer(("127.0.0.1", 0), Model) as service,
    ):
        threading.Thread(target=service.serve_forever, daemon=True).start()
        try:
            run(Path(directory).resolve(), service, args)
        finally:
            service.shutdown()
