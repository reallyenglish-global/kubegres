#!/usr/bin/env bash
# Standalone single-database rehearsal. This is not a controller hook.
set -euo pipefail
export LC_ALL=C
umask 077

fail() { printf 'dump-restore: %s\n' "$*" >&2; exit 1; }
usage() {
  cat <<'EOF'
Usage: bash dump-restore.sh --isolated [--restore] \
  SOURCE_HOST SOURCE_PORT SOURCE_MAJOR SOURCE_USER SOURCE_PASSFILE SOURCE_CA \
  TARGET_HOST TARGET_PORT TARGET_MAJOR TARGET_USER TARGET_PASSFILE TARGET_CA DATABASE

Use two independently provisioned, isolated direct primary endpoints and a
trusted database. By default this only checks the endpoints and target absence.
--restore explicitly permits creation of DATABASE on the target; it must not exist.
Each endpoint requires TLS verify-full and an explicit CA path.
EOF
}
if [[ ${1:-} == --help ]]; then usage; exit 0; fi
if [[ ${1:-} != --isolated ]]; then usage >&2; exit 2; fi
shift
restore=0
if [[ ${1:-} == --restore ]]; then
  restore=1
  shift
fi
if (( $# != 13 )); then usage >&2; exit 2; fi
source=("${@:1:6}")
target=("${@:7:6}")
db=${13}

# One literal DNS hostname, no host lists, sockets, conninfo strings or URIs.
validate_endpoint() {
  local label=$1 host=$2 port=$3 major=$4 user=$5 passfile=$6 ca=$7
  local dns_label='[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?'
  [[ ${#host} -le 253 && $host =~ ^$dns_label(\.$dns_label)*$ ]] || fail "invalid $label hostname"
  [[ $port =~ ^[1-9][0-9]{0,4}$ ]] && (( port <= 65535 )) || fail "invalid $label port"
  [[ $major =~ ^[1-9][0-9]?$ ]] && (( major >= 10 )) || fail "invalid $label major"
  [[ $user =~ ^[a-z_][a-z_0-9]{0,62}$ ]] || fail "invalid $label user"
  [[ $passfile = /* && -f $passfile && -r $passfile ]] || fail "invalid $label password file"
  [[ $ca = /* && -f $ca && -r $ca ]] || fail "invalid $label CA file"
}
validate_endpoint source "${source[@]}"
validate_endpoint target "${target[@]}"
[[ ${source[0],,} != "${target[0],,}" ]] || fail 'source and target hostnames must be distinct'
[[ ${source[4]} != "${target[4]}" && ! ${source[4]} -ef ${target[4]} ]] || fail 'use separate endpoint password files'
(( target[2] >= 17 && target[2] > source[2] )) || fail 'target major must be newer and at least 17'
[[ $db =~ ^[a-z_][a-z_0-9]{0,62}$ && $db != postgres && $db != template0 && $db != template1 ]] || fail 'invalid application database name'

# PostgreSQL child processes get a fixed allowlist rather than inherited PG*,
# HOME, service definitions, locale, startup files, or dynamic-loader settings.
# Tool paths come from the operator's trusted PATH and must match the target major.
psql=$(type -P psql) || fail 'psql not found'
dump=$(type -P pg_dump) || fail 'pg_dump not found'
restore_cmd=$(type -P pg_restore) || fail 'pg_restore not found'
for tool in "$psql" "$dump" "$restore_cmd"; do
  version=$(env -i LC_ALL=C "$tool" --version) || fail "cannot get ${tool##*/} version"
  [[ $version =~ \(PostgreSQL\)\ ([0-9]+)\. && ${BASH_REMATCH[1]} == "${target[2]}" ]] ||
    fail "${tool##*/} must match the target major"
done

connect() {
  local host=$1 port=$2 user=$4 passfile=$5 ca=$6 database=$7 options=$8
  local session_attrs=read-write
  shift 8
  # The dump requires a primary but its own session is explicitly read-only.
  if [[ -n $options ]]; then session_attrs=primary; fi
  exec env -i LC_ALL=C PGHOST="$host" PGPORT="$port" PGUSER="$user" PGDATABASE="$database" \
    PGPASSFILE="$passfile" PGSSLMODE=verify-full PGSSLROOTCERT="$ca" PGSSLCERTMODE=disable \
    PGGSSENCMODE=disable PGCONNECT_TIMEOUT=5 PGTARGETSESSIONATTRS="$session_attrs" \
    PGREQUIREAUTH=scram-sha-256 PGOPTIONS="$options" "$@"
}
query() (
  local host=$1 port=$2 major=$3 user=$4 passfile=$5 ca=$6 database=$7 statement=$8
  connect "$host" "$port" "$major" "$user" "$passfile" "$ca" "$database" '' \
    "$psql" -X -qAt -w -v ON_ERROR_STOP=1 -v "db=$db" <<< "$statement"
)
check_primary() {
  local label=$1 database=$2 host=$3 port=$4 major=$5 user=$6 passfile=$7 ca=$8 reply
  reply=$(query "$host" "$port" "$major" "$user" "$passfile" "$ca" "$database" "
    SELECT current_setting('server_version_num')::int / 10000,
           NOT pg_is_in_recovery() AND current_setting('transaction_read_only') = 'off',
           current_database();") || fail "$label primary probe failed"
  [[ ${reply%%|*} == "$major" ]] || fail "$label major mismatch (expected $major, got ${reply%%|*})"
  [[ $reply == "$major|t|$database" ]] || fail "$label is not the expected writable primary/database"
}
check_target() {
  local present
  check_primary target postgres "${target[@]}"
  present=$(query "${target[@]}" postgres "SELECT EXISTS (SELECT FROM pg_database WHERE datname = :'db');") ||
    fail 'cannot check target database absence'
  [[ $present == f ]] || fail 'target database already exists or absence not proven; use a fresh target'
}

check_primary source "$db" "${source[@]}"
check_target
if (( ! restore )); then
  printf '%s\n' 'Check passed: source and target primaries match expected majors; target database is absent. No dump or restore attempted.'
  exit 0
fi

work= client_pid= cancelled=
restore_started=0
cleanup() {
  local rc=$?
  trap '' INT TERM
  rc=${cancelled:-$rc}
  if [[ -n $work ]] && ! rm -rf -- "$work"; then
    printf '%s\n' 'dump-restore: could not remove private archive directory; secure it and investigate' >&2
    if (( rc == 0 )); then rc=1; fi
  fi
  if (( rc && restore_started )); then
    printf '%s\n' 'dump-restore: target may be partial; do not retry against it. Investigate and qualify a fresh target.' >&2
    if [[ -n $cancelled ]]; then
      printf '%s\n' 'dump-restore: in-flight server statements may still finish; cancellation does not roll back the restore.' >&2
    fi
  fi
  exit "$rc"
}

# Keep exactly one asynchronous job, with job control off. Bash resolves %+ to
# its own single-process job and signals that child, not our process group or
# a remembered numeric PID that might have been recycled after wait.
set +m
stop_client() {
  trap '' INT TERM
  # Async commands may inherit ignored SIGINT, so forward TERM for either signal.
  builtin kill -TERM %+ 2>/dev/null || :
  sleep 1
  builtin kill -KILL %+ 2>/dev/null || :
  wait "$client_pid" 2>/dev/null || :
  exit "$cancelled"
}
cancel() {
  cancelled=${cancelled:-$1}
  if [[ -n $client_pid ]]; then stop_client; fi
}
check_cancel() {
  [[ -n $cancelled ]] || return 0
  if [[ -n $client_pid ]]; then stop_client; fi
  exit "$cancelled"
}
run_client() {
  local rc=0
  check_cancel
  "$@" &
  client_pid=$!
  # A trap between launch and PID assignment latches the signal for this check.
  check_cancel
  wait "$client_pid" || rc=$?
  client_pid=
  check_cancel
  return "$rc"
}
trap cleanup EXIT
trap 'cancel 130' INT
trap 'cancel 143' TERM
work=$(mktemp -d "${TMPDIR:-/tmp}/kubegres-upgrade-XXXXXXXX") || fail 'cannot allocate private dump directory'
archive=$work/database.dump
run_client connect "${source[@]}" "$db" '-c default_transaction_read_only=on' "$dump" \
  --no-password --format=custom --large-objects --no-publications --no-subscriptions \
  --lock-wait-timeout=10s --file="$archive" || fail 'dump failed; restore not attempted'
[[ -s $archive ]] && run_client env -i LC_ALL=C "$restore_cmd" --list "$archive" >/dev/null ||
  fail 'archive missing or unreadable; restore not attempted'

# Recheck after the whole dump. CREATE DATABASE in the archive (no --clean)
# also fails at the first error if the name was claimed before creation.
check_cancel
check_target
restore_started=1
run_client connect "${target[@]}" postgres '' "$restore_cmd" --no-password --dbname=postgres \
  --create --exit-on-error --no-owner --no-privileges --no-tablespaces "$archive" || fail 'restore failed'
printf '%s\n' 'Restore completed on the isolated target. Validate it before any downstream use; no cutover was performed.'
