# Enterprise operations and recovery

Use this procedure with the [Standalone deployment](README.md) or the
[Gateway API companion](../kubernetes-enterprise/README.md). The public
[Standalone storage](https://docs.solo.io/agentgateway/standalone/latest/documentation/setup/storage/),
[Fleet](https://docs.solo.io/agentgateway/standalone/latest/documentation/setup/fleet/about/)
and [Kubernetes architecture](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/about/architecture/gateway-only/)
guides inform the two management models. The formats and results below apply
to this fork. Commercial binaries, migrations and CRDs are outside this matrix.

## Compatibility and rollout

| Profile | Source of truth | Rollback boundary |
| --- | --- | --- |
| Pre-audit Standalone, reproducible from d8fe4f8a | Hybrid YAML and directory in PostgreSQL | Read probe only, using the old YAML and no new policy fields. Freeze writes and block public traffic. |
| Current Standalone | File-owned listeners, issuer and model catalog, database-owned directory and keys | Test the previous binary on a clone first. Preserve the current audit history, outboxes and ledger. A downgrade skips enforcement added after that build. |
| Fleet | Same baseline and issuer, one PostgreSQL database or schema per fleet | Use the approved release history for traffic rollback. Never attach a pre-Fleet writer. Directory changes and keys need separate recovery. |
| Gateway API | Kubernetes objects and native xDS, PostgreSQL for runtime usage | Restore CRDs, authoritative objects, Secrets and proxy version together. An old proxy can ignore budget metadata. Keep ingress closed until probes pass. |

1. Inventory the gateway and controller builds, CRD versions, Helm values,
   YAML digest, issuer, secret versions, PostgreSQL major, fleet release IDs
   and each replica's applied generation. Record expected grants and denials,
   per-organization monthly statements, audit chain heads and holds privately.
2. Drain management writes and pending approvals, stop new traffic and drain
   usage before a cold backup. Stop gateway processes cleanly. Preserve each
   replica's private outbox separately. Use a consistent PostgreSQL backup
   with the WAL required for recovery. For a filesystem copy, stop the entire
   cluster cleanly and include any external tablespaces. Keep backups encrypted.
   Back up Kubernetes and GitOps sources separately. Test on an isolated copy.
3. Validate the new file with the new binary. Start a canary on the clone,
   check migrations, verify a denied and allowed request, and compare the
   directory and ledger. Deploy compatible proxies before new policies.
   Check every replica before directing traffic or resuming writes. Avoid
   simultaneous writers from different versions. Keep the old release and
   backup until the retention window closes.
4. If validation fails, remove canaries from service. Roll back traffic with
   the previous approved projection where possible. For a binary downgrade
   that cannot enforce current restrictions, keep traffic fenced and recover
   a compatible build first. Never drop newer tables to make an old binary start.

## Failure handling

- **Database outage.** Keep healthy processes running. Check the applied
  generation in `/api/runtime` and probe an existing allowed route and a known
  denial on each replica. Loaded routes without shared budget checks can keep
  serving. New grants and revocations can be stale. Fence affected tenants at
  ingress for urgent revocation. Budget checks require PostgreSQL. Pause
  changes, monitor disk, queue pressure and delivery failures. Restarting a
  gateway during the outage can strand it at startup.
- **Lost controller or ADS.** Stop rollouts, retain existing proxy processes
  and probe cached routes. An accepted policy or a successful API write alone
  cannot establish convergence. Recover API access, the namespace companion
  and native controller. Check observed generations, attachment and xDS ACKs,
  then verify authorized traffic and denials at every serving endpoint.
  With GitOps, repair the authoritative objects in Git. Deleting the protecting
  policy can expose a route.
- **Lost database.** Isolate writers, archive delivery and public traffic.
  Save damaged storage for investigation. Restore into a clean environment
  with matching PostgreSQL major, YAML and secrets. Recover to the selected
  WAL point if available. Confirm one writable primary. Compare directory,
  revoked keys, effective models, issuer, applied generation, active Fleet
  projection and grants against independent records. Reapply subsequent
  revocations before reopening. Recheck legal holds and compare object digests
  with independent checkpoints using [the archive procedure](README.md).
  If external storage is ahead, keep delivery and purging paused. Recover the
  missing history from retained backups before continuing the chain.
- **Usage reconciliation.** Preserve a copy of the outboxes before reconnecting
  each replica to its original volume. A failed settlement retains the whole
  transaction (up to 16 consecutive events from one organization). If the same
  event repeatedly blocks replay, stop the writer and preserve the original
  files before isolating the affected event for manual reconciliation.
  Check event IDs and attempts, totals,
  supplier USD, budgets, adjustments and closed statements. Delivered events
  have left the outbox. A restored database can lose them. Use retained WAL,
  external exports and supplier records to reconcile missing charges and
  document adjustments. An abrupt crash can also lose events queued before
  fsync. Resume writes and traffic only after accounting and access checks pass.

## Rehearsal and measurements

Run [the upgrade drill](README.md#upgrade-and-restore-drill) as an unprivileged
user with a clean test environment and both builds. It uses two local gateway
processes, a local model fixture and PostgreSQL 17.12. Use one UTC billing month
for the run. It exercises the pre-audit directory, an upgrade, three rejected
file projections, database loss, spool replay, revocation, cold backup, a
read-only rollback probe, re-upgrade and full directory restore. Keep the
drill's admin listeners private. The script rejects identical binary digests,
checks feature availability and compares runtime build metadata across
restarts. The two test snapshots used here had the same dirty revision label.
Their SHA-256 prefixes were `e9820c71d4aa` and `a9715a5335bd`. For release
testing, record the full digests alongside the source commits.

During database loss the drill captures each offline event ID by organization,
workspace, user and gateway in two successive request batches. After replay
it checks membership of each charge in the correct organization's statement
and matches the originating gateway.

| Run | PG stopped | From outage to replay and revocation | Observed recovery time (RTO test) | Age of recovery point (RPO test) |
| --- | --- | --- | --- | --- |
| 1 | 4.11 s | 5.62 s | 2.28 s | 1.96 s |
| 2 | 4.08 s | 5.67 s | 2.32 s | 2.82 s |
| 3 | 4.11 s | 5.72 s | 2.28 s | 2.08 s |

The RTO timer starts with the simulated loss after the test writers have
exited. It includes stopping PostgreSQL, copying the backup, starting the
database and both processes, checking version 13, both directories, denials,
audit events and statements, then settling new traffic. The RPO column
measures elapsed time from the clean backup point to simulated loss. One new
user, its audit change and one 10-token request fell outside that backup.
At restore, north had four charges, 40 tokens and USD 0.000012600. South
had three charges, 30 tokens and USD 0.000009450. Both use workspace
`ops`. Full statement equality is checked before any new traffic.

In the separate [Kubernetes drill](../kubernetes-enterprise/README.md#reproduce-the-integration-test),
the proxy acknowledged revocation and then lost its local Delta ADS server.
Five probes reached the origin and five revoked calls were denied over
2.30 seconds. This uses kube-apiserver 1.37.0, etcd and a test ADS server
with the repository translator. It does not exercise cluster scheduling,
node loss, certificate expiry or control plane disaster recovery.

These short runs on local storage give a reproducible baseline. They exclude
incident detection, operator response, remote transfers and production data
volumes. Set service targets separately. Rehearse with representative data
and failover infrastructure before assigning an availability commitment.

### Personal budgets and allocation

Add rules to the existing metering budgets in the gateway file on every replica.
Use the immutable directory subject, never the display name or key name.

```yaml
- name: monthly
  subject: {organization: engineering, workspace: search, user: alice}
  limit: {unit: Tokens, amount: 100000}
  reserve: 2048
  timeZone: UTC
  onBudgetExceeded: Block
```

Omit workspace for a per-user limit across that organization. All matching limits
reserve together. Rotating or adding keys does not reset usage. Platform admins
can group **Usage & statements → Reconciliation** by **User**, inspect workspace and user
on line items, export CSV, and see each monthly bucket under **Budgets**.
Unattributed adjustments remain unassigned. Closed statements from older versions
retain their original totals without retrospective user attribution.

Migration 0003 changes the monthly bucket uniqueness constraint in both Standalone
and xDS ledgers. Drain all writers, back up the database and each outbox, then
upgrade gateways together. Older writers cannot reserve against the new index.
Roll back with the matching database and outbox backup before resuming traffic.

See [enterprise acceptance](../../deploy/enterprise/ACCEPTANCE.md) for the
isolated load drill, configurable SLO checks and target-environment evidence.
