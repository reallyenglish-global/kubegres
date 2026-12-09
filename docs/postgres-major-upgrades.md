# PostgreSQL major upgrades: opt-in execution modes

The default remains inert. The `approve-preflight` mode below still executes
only preflight. A separate, explicitly approved [online-copy runner](postgres-major-upgrade-online-copy.md)
can execute preflight, bootstrap, copy and freeze/validation Jobs. Neither mode
executes cutover or cleanup, changes routing, or completes a production upgrade.

## Preflight-only mode

A major-version image edit is not a Kubegres StatefulSet rollout. With only
`approve-preflight`, the optional controller never runs `bootstrap`, `copy`,
`validate`, `cutover`, or `cleanup`, even when preflight succeeds. It does not
change database workloads, storage, routing, credentials, or network policy.

## Enablement and trust boundary

The controller is off by default. Enable it only in **one trusted namespace**
with a reviewed admission policy and Kubernetes 1.34 or newer (stable Job
Pod replacement policy). The normal Kubegres controller and its
permissions are unchanged. Use an operator image containing this controller
and install the updated `MajorUpgrade` CRD first (Helm does not upgrade CRDs).

- Helm: keep `leaderElection.enabled=true` and set `majorUpgrade.enabled=true`
  and `majorUpgrade.namespace=<existing trusted namespace>`. The chart grants
  the manager only plan reads/watch, plan status updates, and Job get/create in
  that namespace. It creates a separate, unbound preflight service account.
- Plain manifest/Kustomize: the default `kubegres.yaml` stays off and does not
  grant these permissions. Use the optional `config/majorupgrade/rbac.yaml`
  (replace the example `upgrade-ops` namespace consistently, and adjust the
  manager service-account subject if the default install names differ). Add
  `--enable-major-upgrade` and `--major-upgrade-namespace=<trusted namespace>`
  to the manager args, retaining `--leader-elect`. Run one logical manager
  with a shared leader-election lock; do not enable overlapping installations.

A preflight is **custom code**, not a sandbox or an authorization mechanism.
The approval annotation is a revision binding, not proof of who approved it.
Use RBAC and admission to restrict plan creation, updates, and approval to
trusted operators; restrict `/status` writes to this controller. Protect the
job/service-account identities and Job/Pod status from other writers. Admission
should enforce sanctioned image digests and restricted pod security, and
prevent injection of sidecars, identity/credential mounts, or other privileges
at both Job and Pod admission. Do not bind permissions or attach registry
credentials to `kubegres-major-upgrade-preflight`. Enforce the deployment's
network/egress policy and resource quotas externally. Do not enable this in
an untrusted or shared-writer namespace. The controller does not install these
policies or qualify custom commands as read-only.

## Prepare and approve one preflight

1. Provide distinct existing `Kubegres` objects in the plan namespace. Set
   `sourceKubegres`, `sourceUID`, `targetKubegres`, and `targetUID` to their
   names and `metadata.uid` values. Match their declared `spec.image` strings
   exactly in `sourceImage` and `targetImage`. The Go planner requires numeric
   tags and the leading numeric component of the target tag to be greater.
   These are Kubernetes object and declared-image checks, **not** proof of
   running PostgreSQL versions, primary identity, storage isolation, backup
   recoverability, capacity, target readiness, or application traffic.
2. Supply a reviewed SHA-256 digest-pinned `preflight.image` and explicit
   `preflight.command` with optional `args`. The command must work as
   UID/GID 65532 with a read-only root filesystem. No host devices, volume mounts,
   source/destination environment, service-account token, or database access
   are provided by the controller. ConfigMap-backed preflight scripts are
   not run by this foundation; package reviewed code in the pinned image.
   Do not put credentials in a plan. Existing future-hook fields remain
   required by the API and are validated as plan descriptions, never executed.
3. After creating the plan and reviewing the stored spec, set the annotation
   `kubegres.reactive-tech.io/approve-preflight` to the exact
   `<metadata.uid>/<metadata.generation>` of that plan. An annotation-only
   update does not change its generation. Old plans and plans missing current
   approval do not dispatch; the sample is deliberately inert.

## Outcomes and recovery

Inspect `.status.conditions[type=Preflight]` and its `observedGeneration`.
`JobCompleted` means only that Kubernetes reported this Job complete, not
that migration is safe. There are no further automated phases. The Job has a
five-minute active deadline, one completion, and no configured retries or TTL.
Kubernetes Jobs do not guarantee exactly-once Pod execution; preflight code
must be safe if interrupted or invoked more than once.

The first dispatch durably claims the plan UID before attempting to create the
Job. An existing Job is observed by exact name, controlling owner, generation,
dispatch ID, and (once recorded) Job UID. Missing, mismatched, failed, and
ambiguous Jobs stop the plan rather than authorize replay. A crash before
create can consume the attempt with no Job; a late create may still appear
after an inconclusive response. Edits after a claim never authorize another
Job, and removing approval or disabling the controller does not stop a Job
already submitted. There is no atomic transaction spanning the approval,
source/target reads, and Job create. Do not edit or replace approved objects
around launch. Deleting the plan can garbage-collect the Job; it does not
undo command effects. Preserve evidence and investigate before creating and
explicitly approving a fresh plan with a new UID.

## Isolated dump/restore reference

The [single-database dump/restore rehearsal](postgres-major-upgrade-dump-restore.md)
can be run independently against disposable PostgreSQL primaries. It is **not**
a `MajorUpgrade` hook, and it does not enable the controller's copy stage.

The separate online-copy mode is a bounded extension, not a production upgrade.
Routing, endpoint/application checks, deployment-qualified fencing, durable
backup/restore/PITR qualification and separately approved cleanup remain future
controller work. Keep issue #101 open until those acceptance gates are met.
