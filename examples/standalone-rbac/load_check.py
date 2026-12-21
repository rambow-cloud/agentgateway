"""Closed-loop load drill against recovery.py's private gateway pair."""

import json
import math
import os
import time
from collections import Counter
from concurrent.futures import ThreadPoolExecutor

import psycopg


def measure(args, digest, drained, period, calls):
    start = time.monotonic()
    deadline = start + args.load_seconds

    def client(index):
        call = calls[index % len(calls)]
        latency = Counter()
        while (before := time.monotonic()) < deadline:
            call()  # A transport, status or usage mismatch fails the drill.
            latency[math.ceil(1000 * (time.monotonic() - before))] += 1
        return latency

    with ThreadPoolExecutor(args.clients) as pool:
        samples = list(pool.map(client, range(args.clients)))
    finished = time.monotonic()
    elapsed = finished - start
    latency = sum(samples, Counter())
    count = latency.total()
    expected = {
        name: sum(s.total() for s in samples[i::2])
        for i, name in enumerate(("east", "west"))
    }
    assert all(expected.values())

    def percentile(p):
        seen = 0
        for ms, n in sorted(latency.items()):
            seen += n
            if seen >= count * p:
                return ms

    with psycopg.connect(
        os.environ["AGW_TEST_TENANT_DATABASE_URL"], autocommit=True
    ) as db:

        def pending():
            return count - db.execute("SELECT count(*) FROM agw_charges").fetchone()[0]

        backlog = pending()
        print(f"{count} requests, {backlog} pending at end of load", flush=True)
        while not drained() or pending() > 0:
            if time.monotonic() - finished >= args.max_drain_seconds:
                raise AssertionError(
                    f"Ledger drain timed out, {pending()} missing charges"
                )
            time.sleep(0.25)
        drain_seconds = time.monotonic() - finished
        rows = db.execute("""
            SELECT gateway, count(DISTINCT id), count(*),
              count(*) FILTER (WHERE organization='north' AND workspace='ops'
                AND principal='alice' AND tokens=10 AND state='settled' AND amount=10)
            FROM agw_usage_events FULL JOIN agw_charges ON event_id=id
            FULL JOIN agw_team_holds USING (event_id)
            GROUP BY gateway
        """).fetchall()
        assert {g: (ids, n, valid) for g, ids, n, valid in rows} == {
            g: (n, n, n) for g, n in expected.items()
        }, rows
        assert db.execute("""
            SELECT organization, workspace, principal, name, period, used, reserved, unknown, overflow
            FROM agw_team_months
        """).fetchall() == [
            ("north", "", "alice", "personal", period, count * 10, 0, 0, 0)
        ]

    rps = count / elapsed
    p95 = percentile(0.95)
    passed = (
        rps >= args.min_rps
        and p95 <= args.max_p95_ms
        and drain_seconds <= args.max_drain_seconds
    )
    print(
        json.dumps(
            dict(
                passed=passed,
                backlog=backlog,
                drain_seconds=round(drain_seconds, 3),
                max_drain_seconds=args.max_drain_seconds,
                gateway_sha256=digest,
                clients=args.clients,
                seconds=round(elapsed, 3),
                requests=expected,
                tokens=count * 10,
                rps=round(rps, 2),
                p50_ms=percentile(0.5),
                p95_ms=p95,
                p99_ms=percentile(0.99),
                min_rps=args.min_rps,
                max_p95_ms=args.max_p95_ms,
            )
        )
    )
    assert passed, "Load SLO missed"
