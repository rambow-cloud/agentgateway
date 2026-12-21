"""Verify a downloaded namespace prefix against an independently recorded chain head."""

import argparse
import hashlib
import json
from pathlib import Path


def digest(data):
    return hashlib.sha256(data).hexdigest()


def verify(folder, issuer, org, head, expected):
    if head < 1 or not expected:
        raise ValueError("Supply an independently recorded non-empty chain head")
    previous = ""
    count = 0
    for seq in range(1, head + 1):
        data = (folder / f"{seq:020}.json").read_bytes()
        batch = json.loads(data)
        rows = batch["events"]
        checksum = digest(
            json.dumps(rows, ensure_ascii=False, separators=(",", ":")).encode()
        )
        if (
            not rows
            or batch["manifest"]
            != {
                "version": 1,
                "issuer": issuer,
                "organization": org,
                "count": len(rows),
                "previous": previous,
                "sequence": seq,
                "eventsSha256": checksum,
            }
            or any(row["organization"] != org or not row["status"] for row in rows)
        ):
            raise ValueError(f"Batch {seq} failed manifest verification")
        count += len(rows)
        previous = digest(data)
    if previous != expected:
        raise ValueError("Chain head differs from checkpoint")
    return count


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("folder", type=Path)
    parser.add_argument("issuer")
    parser.add_argument("organization")
    parser.add_argument("sequence", type=int)
    parser.add_argument("sha256")
    args = parser.parse_args()
    count = verify(
        args.folder, args.issuer, args.organization, args.sequence, args.sha256
    )
    print(f"Verified {count} events through batch {args.sequence}")
