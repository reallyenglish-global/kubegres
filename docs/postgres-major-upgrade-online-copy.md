# Online major-upgrade copy runner (experimental, no routing)

This is a bounded extension of [the opt-in MajorUpgrade runner](postgres-major-upgrades.md),
not completion of issue #101 or authorization to use it on a production cluster.
It runs actual, controller-owned Jobs in order:

`preflight → bootstrap → copy → [freeze approval] → validate → CutoverReady`

`cutover` and `cleanup` are **never dispatched**. `Completed` is never reported.
`CutoverReady` means the four configured hook Jobs completed, not that arbitrary
custom hooks prove readiness or that production traffic may safely move. Hooks
are trusted operational code, not a sandbox. A deployment must independently
qualify their evidence and its backup, DDL, writer, storage and routing policies.

## Approvals and durable identity

Enable the existing namespace-scoped controller, permissions and trust policy as
described in the main document. Existing resources remain inert and existing
preflight-only behavior is unchanged. Never convert a plan with a preflight
claim into an online run; create and review a fresh plan instead.

1. Provision an independent, isolated green Kubegres cluster in the same trusted
   namespace. Explicitly pin source/target names, UIDs and declared images.
   Both names and UIDs must differ; target's numeric image major must be newer.
2. Package each reviewed command in a SHA-256 digest-pinned image. All four
   executed hooks require an explicit command. Mutable ConfigMap script mounts
   are rejected. A full-spec digest snapshots commands, args and image digests;
   any spec/generation change after the run claim aborts further dispatch.
3. Set `kubegres.reactive-tech.io/online-copy-consent` on **both Kubegres
   objects** to `<plan UID>/<plan generation>`. Set the plan annotation
   `kubegres.reactive-tech.io/approve-online-copy` to the same value. This
   authorizes bootstrap and online data copy, **not writer downtime**.
4. The controller snapshots both Kubegres specs, writes a durable run ID and
   obtains resourceVersion-guarded `kubegres.reactive-tech.io/online-copy-lock`
   annotations on both objects. A foreign lock, lost lock, removed consent,
   changed UID/image or changed cluster spec blocks the run. This stops this
   migration, not normal Kubegres HA. Live PostgreSQL identity/role checks
   remain mandatory in every hook; object identity alone is insufficient.
5. After copy, inspect the retained evidence and obtain downtime approval. Set
   `kubegres.reactive-tech.io/approve-online-freeze` on the plan to
   `<status.onlineRun.id>/<status.onlineRun.digest>`. Only then may `validate`
   run. Approval is re-read after the write-ahead Job claim and identities are
   checked again. Revocation stops future dispatch, not an already running Job.

Each phase has one deterministic Job name, durable dispatch token and observed
Job UID. Completion checkpoints retain completed Job UIDs. Jobs have a five-minute
active deadline, no configured retries, one Pod/completion, no TTL and no token
mount. A missing, failed, replaced, contradictory or ambiguous Job aborts the
run. A lost create acknowledgement is read back, never deliberately reissued.
A crash after claiming but before creation can consume the attempt with no Job.
There is no atomic transaction between Kubernetes reads, locks and Job creation.
Kubernetes Jobs do not offer exactly-once execution: hooks must also protect
side-effect boundaries in their external database journal.

Locks are **not automatically released**, even on failure, cancellation, success
or CR deletion. They live on the database objects, not a garbage-collected child.
An interrupted acquisition may retain just one lock. Trusted recovery operators
must inspect retained Job/database evidence before separately authorizing lock
removal and qualifying a fresh target/plan. Do not clear status to retry. No
controller path rolls routing back or unfreezes a source after possible target
writes. Deleting a CR/Job is not undoing database writes.

## Explicit credential input

Only the online runner supports `hook.credentialsSecret`: one explicitly named,
namespace-local Secret is mounted read-only at `/credentials`, mode 0440 with
fsGroup 65532. It does not copy database workload environment, mount arbitrary
volumes, inherit a service account, mount a token or grant Kubernetes privileges.
The existing unbound `kubegres-major-upgrade-preflight` identity is reused.
Restrict Secret names, sanctioned images/commands and admission mutation using
deployment RBAC/policy. No inline passwords or DSNs belong in plan args, status
or events. Credential values are not read or hashed by the controller; protect
credential rotation and endpoint pins operationally throughout the approved run.

The reference expects these Secret files:

- `pg_service.conf`: reviewed direct `source` and `target` libpq services; use
  deployment-qualified TLS/authentication. No poolers or read replicas.
- `replication-conninfo`: explicit publisher conninfo usable by the target
  PostgreSQL subscription. This must not rely on a Job-local passfile on the
  database server. Keep this file confidential; never log it.
- `online.env`: trusted shell settings `SOURCE_SYSTEM_ID`, `TARGET_SYSTEM_ID`,
  `SOURCE_MAJOR`, `TARGET_MAJOR`, `WRITER_ROLE`, `TIMEOUT_SECONDS`, and
  `MAX_LAG_BYTES`. This is privileged operator configuration, not untrusted input.

Build `examples/major-upgrade/Dockerfile.logical-copy` locally from its pinned
PostgreSQL 18 client base, review it, and use the resulting immutable image digest
in the four hooks. Set commands to `[bash, /usr/local/bin/logical-copy]`, args to
`[preflight]`, `[bootstrap]`, `[copy]`, and `[validate]` respectively. The controller
injects `KUBEGRES_RUN_ID`, `KUBEGRES_PLAN_DIGEST` and `KUBEGRES_STEP`. Build/push,
credential provisioning and production adoption require separate authorization.

## Reference scope and evidence

`examples/major-upgrade/logical-copy.sh` is a deliberately narrow reference for
one preprovisioned database, public ordinary persistent tables with primary keys,
canonical relation names, ordinary/identity sequences and a dedicated unprivileged,
non-owning application writer role. It rejects materialized/foreign/partitioned
or unlogged relations, missing primary keys, large objects, extra login roles,
extensions other than plpgsql, custom functions/triggers and row security.
It does not migrate cluster globals, ownership or grants (`pg_dump --no-owner
--no-privileges`), qualify arbitrary types/collations, proxy behavior, external
integrations, PITR or cross-database consistency. Operator/admin writes and DDL
must be excluded by deployment policy; disabling a single role does not fence
arbitrary superusers or a fleet. Do not substitute this reference for such policy.

- Preflight checks live system identifiers, expected majors and primary roles,
  the supported inventory and an empty target. Bootstrap repeats preflight,
  claims a target database journal before importing schema, and adds a replicated
  barrier table. Partial targets are never overwritten or restored again.
- Copy claims its journal phase before publication/subscription creation,
  requires every table's sync state `r`, and checks an active valid logical slot,
  WAL retention budget, enabled subscription and live apply worker. It records
  a source column/index fingerprint to reject common schema drift; this is not
  a complete DDL-locking protocol. The target must remain isolated from writers.
- Approved validation rechecks those gates, journals the freeze claim, disables
  the dedicated writer login and terminates its existing sessions. It captures
  a **fixed** source WAL insertion watermark after the drain, inserts a run-bound
  barrier, requires the target's barrier and replication-origin LSN to reach it,
  copies sequence `last_value` **and** `is_called`, and compares SHA-256 of sorted
  table row streams under the freeze. Full-table sorts/scans increase downtime
  and scratch needs: qualify capacity and the five-minute Job deadline for your
  dataset. It leaves the source fenced, subscription/slot and both clusters
  retained. It never moves application traffic or proves backup readiness.

## Executable regression gate

```
make test-fast
make test-major-upgrade-logical-replication
```

CI invokes both. The migration gate creates digest-pinned PG17 and PG18 servers
on a private Docker network with synthetic credentials, no host ports and bounded
container resources. A fake Kubernetes API drives the **real Reconciler**; its
emitted commands and run bindings execute against real servers. No Job completion
is fabricated independently of command exit. This verifies orchestration and SQL,
**not Kubernetes scheduling, Pod replacement, Secret projection or a Kind online
migration**. A full Kind migration/restart test remains an issue #101 gate.

The fixture gates the first COPY statement inside a real table-sync worker and
observes that worker waiting on its advisory lock. Source inserts, updates and
deletes therefore occur **after the publisher copy snapshot**, not merely before
an initial snapshot starts. It then verifies all rows after the final freeze,
watermark/origin, sequence handoff, termination of an existing writer session and
denied post-fence writes. It rejects
unsupported objects, source DDL drift, zero WAL budget, disabled replication,
actual slot deletion and a replacement PG17 publisher with a different system ID.
Separate fresh runs block the final barrier or corrupt target data: the actual
validation command fails, the reconciler aborts without retry/rollback, and the
fence/partial target remain. Controller tests additionally cover ordered durable
claims, missing/replaced/failed Jobs, unacknowledged creates, competing locks,
consent, storage-spec drift, approval revocation and credential isolation.

Remaining #101 boundaries: fully qualified physical/PVC and HA identity exclusion,
complete DDL/schema/extension/collation compatibility policy, deployment-wide
writer fencing, independent durable result attestations for custom hooks, Kind
Job/restart fault coverage, post-upgrade backup/restore/PITR checks, separate
freeze/final-sync/routing/endpoint/application checkpoints, no-target-writes
recovery decisions, and separately approved artifact cleanup. Do not close #101
or call this a merge-ready full online upgrade on the strength of local tests.
