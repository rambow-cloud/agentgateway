"""Closed-loop load drill against recovery.py's private gateway pair."""

import json
import math
import os
import time
from collections import Counter
from concurrent.futures import ThreadPoolExecutor

import psycopg
from verify import eventually


def measure(args, digest, calls):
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
    elapsed = time.monotonic() - start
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
        eventually(
            lambda: (
                db.execute("SELECT count(*) FROM agw_charges").fetchone()[0] >= count
            )
        )
        rows = db.execute("""
            SELECT gateway, count(DISTINCT id), count(*), sum(tokens)
            FROM agw_usage_events JOIN agw_charges ON event_id=id
            WHERE organization='north' AND workspace='ops' AND principal='alice'
            GROUP BY gateway
        """).fetchall()
        assert {g: (ids, n, tokens) for g, ids, n, tokens in rows} == {
            g: (n, n, n * 10) for g, n in expected.items()
        }
        assert db.execute(
            "SELECT sum(used), sum(reserved), sum(unknown) FROM agw_team_months WHERE principal='alice'"
        ).fetchone() == (count * 10, 0, 0)

    rps = count / elapsed
    p95 = percentile(0.95)
    print(
        json.dumps(
            dict(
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
    assert rps >= args.min_rps and p95 <= args.max_p95_ms, "Load SLO missed"
