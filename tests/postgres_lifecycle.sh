#!/usr/bin/env bash
# Exercise the repository's manager against a new, single-node Kind cluster.
set -euo pipefail
cd "$(dirname "$0")/.."
case ${1:-} in
  18) image=postgres:18@sha256:c699303802144847d238196173655dbbecf7a96aeca1565f2b02eb671a1f0b6b ;;
  19) image=postgres:19@sha256:4ea94de574c17f0372722806c949757050fbb1cd7648410fe45d6bba275cc00e ;;
  *) echo 'usage: bash tests/postgres_lifecycle.sh {18|19}' >&2; exit 2 ;;
esac
major=$1
work=$(mktemp -d "${TMPDIR:-/tmp}/kubegres-lifecycle-XXXXXXXX")
name=kg-${work##*-}; name=${name,,}
operator=kubegres-lifecycle:$name
export KUBECONFIG=$work/config KIND_EXPERIMENTAL_PROVIDER=docker
node_image=kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
k() { kubectl --kubeconfig "$KUBECONFIG" --context "kind-$name" "$@"; }
cleanup() {
  rc=$?
  if (( rc != 0 )); then k get pods,pvc,jobs -o wide || :; k get events --sort-by=.lastTimestamp | tail -30 || :; fi
  kind delete cluster --name "$name" --kubeconfig "$KUBECONFIG"
  docker image rm "$operator" >/dev/null || :
  rm -rf -- "$work"
}
if kind get clusters | grep -Fx "$name"; then exit 1; fi
trap cleanup EXIT
kind create cluster --name "$name" --image "$node_image" --kubeconfig "$KUBECONFIG" --wait 120s
mkdir "$work/image"
CGO_ENABLED=0 GOOS=linux go build -o "$work/image/manager" ./cmd
docker build -q -t "$operator" -f - "$work/image" <<'DOCKERFILE'
FROM scratch
COPY manager /manager
USER 65532:65532
ENTRYPOINT ["/manager"]
DOCKERFILE
kind load docker-image "$operator" --name "$name"
# Use the real install manifests (including RBAC), replacing the release image
# before the Deployment is created. Do not edit the working tree.
cp -R config "$work/config-src"
cat > "$work/kustomization.yaml" <<YAML
resources: [config-src/default]
images:
- name: ghcr.io/reallyenglish-global/kubegres
  newName: kubegres-lifecycle
  newTag: $name
YAML
k create -k "$work"
k wait --for=condition=Established --timeout=60s crd --all
k -n kubegres-system rollout status deployment/kubegres-controller-manager --timeout=120s
# Only synthetic data and credentials are used inside this disposable cluster.
k create secret generic credentials --from-literal=super="$(openssl rand -hex 16)" --from-literal=replication="$(openssl rand -hex 16)"
k apply -f - <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: backups}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 128Mi}}
---
apiVersion: kubegres.reactive-tech.io/v1
kind: Kubegres
metadata: {name: lifecycle}
spec:
  replicas: 2
  image: $image
  # A primary deletion may legitimately trigger automatic failover. Isolate
  # same-PVC replacement from the promotion exercised afterwards.
  failover: {isDisabled: true}
  database: {size: 256Mi}
  backup: {schedule: '0 0 1 1 *', pvcName: backups, volumeMount: /backups}
  env:
  - name: POSTGRES_PASSWORD
    valueFrom: {secretKeyRef: {name: credentials, key: super}}
  - name: PGPASSWORD
    valueFrom: {secretKeyRef: {name: credentials, key: super}}
  - name: POSTGRES_REPLICATION_PASSWORD
    valueFrom: {secretKeyRef: {name: credentials, key: replication}}
YAML
until_ok() {
  local end=$((SECONDS+300))
  until "$@"; do
    if (( SECONDS >= end )); then echo "Timed out: $*" >&2; return 1; fi
    sleep 3
  done
}
role() { k get pods -l "app=lifecycle,replicationRole=$1" -o jsonpath='{.items[*].metadata.name}'; }
sql() { k exec "$1" -- psql -XqAt -v ON_ERROR_STOP=1 -U postgres -d postgres -c "$2"; }
expect() { local out; out=$(sql "$1" "$2") && [[ $out == "$3" ]]; }
ready_role() { local p; p=$(role "$1") && [[ -n $p ]] && k wait --for=condition=Ready --timeout=2s "pod/$p"; }
until_ok ready_role primary
primary=$(role primary)
version=$(sql "$primary" 'SHOW server_version_num'); [[ $((version/10000)) == "$major" ]]
echo "Verified $image server_version_num=$version"
until_ok ready_role replica
replica=$(role replica)
until_ok expect "$primary" "SELECT count(*) FROM pg_stat_replication WHERE state='streaming'" 1
rows='SELECT string_agg(id::text, chr(44) ORDER BY id) FROM lifecycle_marker'
until_ok expect "$replica" 'SELECT pg_is_in_recovery()' t
sql "$primary" 'CREATE TABLE lifecycle_marker (id integer PRIMARY KEY); INSERT INTO lifecycle_marker VALUES (1)'
until_ok expect "$replica" "$rows" 1
echo 'Verified streaming replication and marker replay'
uid() { k get "$1" -o jsonpath='{.metadata.uid}'; }
claim() { k get pod "$primary" -o jsonpath='{.spec.volumes[?(@.name=="postgres-db")].persistentVolumeClaim.claimName}'; }
old=$(uid "pod/$primary"); pvc=$(claim); pvuid=$(uid "pvc/$pvc")
k delete pod "$primary" --wait=true
replaced() { local new; new=$(uid "pod/$primary") && [[ -n $new && $new != "$old" ]]; }
until_ok replaced
until_ok expect "$primary" "$rows" 1
[[ $(claim) == "$pvc" && $(uid "pvc/$pvc") == "$pvuid" ]]
echo 'Verified marker on replacement pod with original PVC'
until_ok ready_role primary
until_ok expect "$primary" "SELECT count(*) FROM pg_stat_replication WHERE state='streaming'" 1
pre_stop_path='{.spec.containers[0].lifecycle.preStop.exec.command}'
expected_pre_stop=$(k get pod "$replica" -o "jsonpath=$pre_stop_path")
[[ -n "$expected_pre_stop" ]]
k patch kubegres lifecycle --type=merge -p "{\"spec\":{\"failover\":{\"isDisabled\":false,\"promotePod\":\"$replica\"}}}"
promotion_step='Failing over by promoting a Replica DB as a Primary DB'
step() { k get kubegres lifecycle -o jsonpath='{.status.blockingOperation.stepId}'; }
in_promotion() { [[ $(step) == "$promotion_step" ]]; }
until_ok in_promotion
# Restart the operator while the promotion is persisted as active. The
# StatefulSet controller can finish starting the promoted Pod independently.
manager() { k -n kubegres-system "$@"; }
manager_pod=$(manager get pods -l control-plane=controller-manager -o jsonpath='{.items[0].metadata.name}')
[[ -n "$manager_pod" ]]
manager scale deployment/kubegres-controller-manager --replicas=0
manager wait --for=delete --timeout=90s "pod/$manager_pod"
in_promotion
promoted() { [[ $(role primary) == "$replica" ]] && expect "$replica" 'SELECT pg_is_in_recovery()' f; }
until_ok promoted
[[ $(k get pod "$replica" -o "jsonpath=$pre_stop_path") == "$expected_pre_stop" ]]
[[ $(k get pod "$replica" -o jsonpath='{.spec.containers[0].lifecycle.postStart.exec.command[2]}') == '/tmp/promote_replica_to_primary.sh' ]]
promoted_uid=$(uid "pod/$replica")
promoted_sts=$(k get pod "$replica" -o jsonpath='{.metadata.ownerReferences[?(@.kind=="StatefulSet")].name}')
revision() { k get "statefulset/$promoted_sts" -o jsonpath='{.status.updateRevision}'; }
promoted_revision=$(revision)
[[ -n "$promoted_revision" ]]
manager scale deployment/kubegres-controller-manager --replicas=1
manager rollout status deployment/kubegres-controller-manager --timeout=120s
sql "$replica" 'INSERT INTO lifecycle_marker VALUES (2)'
new_replica_ready() { local p; p=$(role replica) && [[ -n $p && $p != "$replica" ]] && expect "$p" "$rows" '1,2'; }
until_ok new_replica_ready
no_active_operation() { local active; active=$(step) && [[ -z "$active" ]]; }
until_ok no_active_operation
echo 'Verified promotion, post-promotion write and new standby replay'
cron=$(k get cronjob -o jsonpath='{.items[0].metadata.name}')
k create job --from="cronjob/$cron" backup-check
k wait --for=condition=complete --timeout=180s job/backup-check
# Restore into an independent server. pg_dumpall -c emits unconditional DROP
# ROLEs: create their empty counterparts, using a distinct restore superuser.
k apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: restore}
spec:
  volumes: [{name: backups, persistentVolumeClaim: {claimName: backups, readOnly: true}}]
  containers:
  - name: restore
    image: $image
    env:
    - {name: POSTGRES_USER, value: restore_admin}
    - name: POSTGRES_PASSWORD
      valueFrom: {secretKeyRef: {name: credentials, key: super}}
    volumeMounts: [{name: backups, mountPath: /backups, readOnly: true}]
YAML
k wait --for=condition=Ready --timeout=120s pod/restore
until_ok k exec restore -- pg_isready -h 127.0.0.1 -U restore_admin -d postgres
[[ $(k exec restore -- psql -XAt -U restore_admin -d postgres -c "SELECT to_regclass('lifecycle_marker') IS NULL") == t ]]
k exec restore -- bash -euo pipefail -c '
  psql -X -v ON_ERROR_STOP=1 -U restore_admin -d postgres -c "CREATE ROLE postgres; CREATE ROLE replication"
  gzip -dc /backups/lifecycle-backup-*.gz | psql -Xq -v ON_ERROR_STOP=1 -U restore_admin -d postgres
'
[[ $(k exec restore -- psql -XAt -U restore_admin -d postgres -c "$rows") == '1,2' ]]
echo 'Verified CronJob dump restored both markers on a fresh PostgreSQL server'
[[ $(uid "pod/$replica") == "$promoted_uid" && $(revision) == "$promoted_revision" ]]
[[ $(k get pod "$replica" -o "jsonpath=$pre_stop_path") == "$expected_pre_stop" ]]
[[ $(k get pod "$replica" -o jsonpath='{.spec.containers[0].lifecycle.postStart.exec.command[2]}') == '/tmp/promote_replica_to_primary.sh' ]]
echo 'Verified both lifecycle hooks across operator restart during promotion without another primary rollout'
