# MaintenanceOperation: observation only

**Do not drain a node on the strength of this status.** `TopologyObserved`
means that two Ready database Pods, one primary and one replica, were found
on distinct Ready Node UIDs, including the requested target. It proves neither
zone diversity nor PostgreSQL health. No step authorizes disruption, changes a
PDB, creates a StatefulSet, fences a writer or promotes a replica.

## Trust boundary

The default manager does not watch operations or hold clusters. To opt in,
use a manager built from this source with `--leader-elect` and
`--maintenance-namespace=<trusted-namespace>`. Do not run competing managers
or upgrade automation there. The manager rejects an overlapping MajorUpgrade
namespace. Both operation CRDs must be installed. In addition to normal
manager access, grant only:

- in that namespace: `get/list/watch` on `maintenanceoperations`, `update`
  on `maintenanceoperations/status`, and `list` on `majorupgrades` in
  `kubegres.reactive-tech.io`;
- cluster-wide: `get` on core `nodes`.

These extra grants are deliberately not part of the default installation.
Only the approved automation service account should be able to create or
patch operations. Restrict status to the manager and forbid deletion of
active operations through admission policy. Anyone with patch permission
can approve, pause recovery or release a hold. Annotations bind an action to
an object; they do not authenticate a person. The trusted workflow must
verify human approvals and retain its external audit log. Do not put secrets
in these fields.

## Lifecycle

1. Start with a stable two-instance cluster. Set `spec.kubegresRef.name`,
   `targetNode.uid` (and optionally its matching name), purpose, a short future
   expiry, `requesterIdentity` and `approvalReference`. Create a fresh object;
   do not edit its spec. Unapproved intent alone does not freeze the cluster.
2. After review, set the operation annotation
   `kubegres.reactive-tech.io/approve-maintenance` to
   `<operation UID>:<Kubegres UID>:1`. Only generation 1 is accepted.
   An approved operation holds **all ordinary reconciliation** for that
   cluster, including scaling, generic failover and repair. This can extend an
   outage. The hold is checked on entry; it cannot cancel work already in
   flight. A failed operation list blocks enforcement in the opted-in
   namespace. Do not use this as a distributed lock or a database fence.
3. Inspect `status.conditions`, `operationID` and the latest history entry.
   The observer polls every five seconds; disappearing Pods can leave no
   eviction evidence. A pause survives metadata conflicts through bounded
   retries, but a crash or persistent write outage before status is stored can
   lose the observation. A witnessed eviction is `planned_voluntary_unknown`,
   even on the target, because this stage grants no drain permit. Missing or
   conflicting evidence pauses observation. Removing approval does not
   release a bound operation. A scale change requires abort and a fresh
   operation after ordinary reconciliation converges.
4. After investigation and fresh human approval, set
   `kubegres.reactive-tech.io/resume-maintenance` to the latest history
   entry's `evidence.resumeToken`. A failed attempt rotates the token.
   Resume only repeats observation. To release the hold, set
   `kubegres.reactive-tech.io/abort-maintenance` to the operation UID and
   verify `Aborted`, or wait for expiry (`Closed`). Deletion or disabling the
   observer also removes the guard; never use either as an abort protocol.

Run `make test-fast` for the fake-client restart and stop-condition tests.
Multi-node relocation, streaming and replay-lag sampling, fencing, endpoint
withdrawal, promotion and standby rejoin remain separate acceptance gates.
