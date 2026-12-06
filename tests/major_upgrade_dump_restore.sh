#!/usr/bin/env bash
# Opt-in: real PostgreSQL servers on a fresh, internal Docker network.
set -euo pipefail
cd "$(dirname "$0")/.."
recipe=$PWD/examples/major-upgrade/dump-restore.sh
source_image=docker.io/library/postgres:17@sha256:846a7ddaa67a4b354ae1d21087b683901aa6113a4ed626d3787cfbf6c85e3e07
target_image=docker.io/library/postgres:18@sha256:c699303802144847d238196173655dbbecf7a96aeca1565f2b02eb671a1f0b6b

# Do not inherit a possibly remote Docker endpoint or context.
docker_local() { env -u DOCKER_CONTEXT -u DOCKER_HOST docker --host unix:///var/run/docker.sock "$@"; }

umask 077
work=$(mktemp -d "${TMPDIR:-/tmp}/kubegres-dump-restore-XXXXXXXX")
name=${work##*/}; name=${name,,}
network_id= source_id= target_id= client_id=
cleanup() {
  local rc=$?
  if [[ -n $client_id ]]; then docker_local rm -fv "$client_id" >/dev/null || rc=1; fi
  if [[ -n $source_id ]]; then docker_local rm -fv "$source_id" >/dev/null || rc=1; fi
  if [[ -n $target_id ]]; then docker_local rm -fv "$target_id" >/dev/null || rc=1; fi
  if [[ -n $network_id ]]; then
    docker_local network rm "$network_id" >/dev/null || rc=1
    if docker_local network inspect "$network_id" >/dev/null 2>&1; then rc=1; fi
  fi
  rm -rf -- "$work"
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

# Fetch immutable public images before starting the network-isolated fixture.
for image in "$source_image" "$target_image"; do
  docker_local image inspect "$image" >/dev/null 2>&1 || docker_local pull "$image"
done
network_id=$(docker_local network create --internal "$name")
[[ $(docker_local network inspect -f '{{.Internal}}' "$network_id") == true ]] || fail 'network is not internal'
source_password=$(openssl rand -hex 24)
target_password=$(openssl rand -hex 24)
dump_password=$(openssl rand -hex 24)
printf '%s\n' "$source_password" > "$work/source-password"
printf '%s\n' "$target_password" > "$work/target-password"
mkdir "$work/client"
# Actual endpoint-scoped passfiles (no real secrets and no wildcard host/port/db).
printf 'pg-source:5432:upgrade_fixture:postgres:%s\n' "$source_password" > "$work/client/source pass"
printf 'pg-source:5432:upgrade_fixture:dump_reader:%s\n' "$dump_password" > "$work/client/dump pass"
printf 'pg-target:5432:postgres:postgres:%s\npg-target:5432:upgrade_fixture:postgres:%s\n' \
  "$target_password" "$target_password" > "$work/client/target pass"
start_server() {
  local side=$1 image=$2; shift 2
  local aliases=(--network-alias "pg-$side")
  if [[ $side == target ]]; then aliases+=(--network-alias pg-wrong-name); fi
  # Independently trusted, short-lived self-signed certificates for the two
  # synthetic hosts. Only the corresponding server sees its private key.
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=pg-$side" \
    -addext "subjectAltName=DNS:pg-$side" -keyout "$work/$side-key" \
    -out "$work/client/$side.crt" 2>"$work/openssl-$side.log" || fail 'fixture certificate generation failed'
  docker_local run -d --name "$name-$side" --network "$network_id" "${aliases[@]}" \
    --mount "type=bind,src=$work/$side-password,dst=/fixture-password,readonly" \
    --mount "type=bind,src=$work/$side-key,dst=/fixture-key,readonly" \
    --mount "type=bind,src=$work/client/$side.crt,dst=/fixture-cert,readonly" \
    -e POSTGRES_PASSWORD_FILE=/fixture-password --entrypoint bash "$image" -ec '
      install -d -o postgres -g postgres -m 0700 /fixture-tls
      install -o postgres -g postgres -m 0600 /fixture-key /fixture-tls/server.key
      install -o postgres -g postgres -m 0644 /fixture-cert /fixture-tls/server.crt
      exec docker-entrypoint.sh postgres -c ssl=on -c ssl_key_file=/fixture-tls/server.key \
        -c ssl_cert_file=/fixture-tls/server.crt "$@"
    ' bash "$@"
}
source_id=$(start_server source "$source_image" -c wal_level=logical)
target_id=$(start_server target "$target_image")

sql() {
  docker_local exec "$1" psql -XqAt -v ON_ERROR_STOP=1 -U postgres -d "$2" -c "$3"
}
expect() {
  local actual
  actual=$(sql "$1" "$2" "$3") || fail 'SQL assertion query failed'
  [[ $actual == "$4" ]] || fail "expected '$4', got '$actual'"
}
ready() {
  # The official image's init server is socket-only; wait for final TCP startup.
  local end=$((SECONDS+60))
  until docker_local exec "$1" pg_isready -q -h 127.0.0.1 -p 5432; do
    (( SECONDS < end )) || fail 'PostgreSQL did not become ready'
    sleep 1
  done
}
for id in "$source_id" "$target_id"; do
  [[ $(docker_local inspect -f '{{len .NetworkSettings.Networks}}/{{len .HostConfig.PortBindings}}' "$id") == 1/0 ]] || fail 'unexpected network or published ports'
  ready "$id"
done
expect "$source_id" postgres "SELECT current_setting('server_version_num')::int / 10000" 17
expect "$target_id" postgres "SELECT current_setting('server_version_num')::int / 10000" 18
printf 'Source %s server_version_num=%s\n' "$source_image" "$(sql "$source_id" postgres 'SHOW server_version_num')"
printf 'Target %s server_version_num=%s\n' "$target_image" "$(sql "$target_id" postgres 'SHOW server_version_num')"
docker_local exec "$target_id" bash -c 'psql --version; pg_dump --version; pg_restore --version'

sql "$source_id" postgres 'CREATE DATABASE upgrade_fixture TEMPLATE template0'
sql "$source_id" postgres "CREATE ROLE dump_reader LOGIN PASSWORD '$dump_password'"
sql "$source_id" upgrade_fixture "
  CREATE TABLE marker (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, payload text);
  INSERT INTO marker (payload) VALUES ('synthetic');
  SELECT setval('marker_id_seq', 41, true);
  SELECT lo_from_bytea(43210, decode('00c0ffee', 'hex'));
  CREATE PUBLICATION fixture_publication FOR TABLE marker;
  SET client_min_messages = error;
  CREATE SUBSCRIPTION fixture_subscription CONNECTION 'host=unused.invalid dbname=unused' PUBLICATION unused WITH (connect = false);
" >/dev/null

[[ -f $recipe ]] || fail 'recipe is missing (expected on RED)'
source_host=pg-source
target_host=pg-target
target_ca=/credentials/target.crt
client_docker() {
  local user=$1 passfile=$2 major=$3; shift 3
  local run_mode=$1 launcher=$2; shift 2
  docker_local run "$run_mode" --network "$network_id" --user "$(id -u):$(id -g)" --volume "$recipe:/recipe.sh:ro" \
    --mount "type=bind,src=$work/client,dst=/credentials,readonly" \
    -e PGHOSTADDR=127.0.0.1 -e PGPORT=1 -e PGOPTIONS='-c default_transaction_read_only=on' \
    -e PGSERVICE=bogus -e PGPASSWORD=bogus -e PGSSLMODE=disable \
    --entrypoint bash "$target_image" -c "$launcher" bash /recipe.sh --isolated "$@" \
      "$source_host" 5432 "$major" "$user" "/credentials/$passfile" /credentials/source.crt \
      "$target_host" 5432 18 postgres '/credentials/target pass' "$target_ca" upgrade_fixture
}
run_recipe() { client_docker "$1" "$2" "$3" --rm 'exec bash "$@"' "${@:4}"; }
absent() {
  expect "$target_id" postgres "SELECT count(*) FROM pg_database WHERE datname='upgrade_fixture'" 0
}
reject() {
  local label=$1 message=$2; shift 2
  if rejection_output=$(run_recipe "$@" 2>&1); then fail "$label unexpectedly succeeded"; fi
  [[ $rejection_output == *"$message"* ]] || fail "$label: unexpected diagnostic: $rejection_output"
}

# The same SELECT-denied source role used in the dump failure below can
# perform the default checks; even a dump attempt in default mode would fail.
run_recipe dump_reader 'dump pass' 17
absent
expect "$source_id" upgrade_fixture 'SELECT payload FROM marker WHERE id=1' synthetic
echo 'PASS: read-only default does not try to dump or create the database'

reject 'wrong source major' 'source major mismatch' postgres 'source pass' 16 --restore
absent
echo 'PASS: wrong live source major does not create target'

target_ca=/credentials/source.crt reject 'wrong target CA' 'certificate verify failed' postgres 'source pass' 17 --restore
absent
echo 'PASS: wrong target CA is rejected before writes'

target_host=pg-wrong-name reject 'wrong target TLS hostname' 'does not match host name' postgres 'source pass' 17 --restore
absent
echo 'PASS: a trusted target certificate is rejected for the wrong hostname'

source_host=pg-source,pg-target reject 'libpq host list' 'invalid source hostname' postgres 'source pass' 17 --restore
absent
echo 'PASS: a libpq multi-host fallback cannot be supplied'

sql "$target_id" postgres 'ALTER DATABASE postgres SET default_transaction_read_only = on'
reject 'read-only target' 'session is read-only' postgres 'source pass' 17 --restore
absent
sql "$target_id" template1 'ALTER DATABASE postgres RESET default_transaction_read_only'
echo 'PASS: a target primary with read-only sessions is rejected'

reject 'dump failure' 'permission denied for table marker' dump_reader 'dump pass' 17 --restore
[[ $rejection_output == *'dump failed; restore not attempted'* ]] || fail 'dump error did not stop before restore'
absent
echo 'PASS: real pg_dump permission failure does not create target'

sql "$target_id" postgres 'CREATE DATABASE upgrade_fixture TEMPLATE template0'
sql "$target_id" upgrade_fixture 'CREATE TABLE sentinel (id integer); INSERT INTO sentinel VALUES (72)'
reject 'existing target' 'target database already exists' postgres 'source pass' 17 --restore
expect "$target_id" upgrade_fixture 'SELECT id FROM sentinel' 72
expect "$target_id" upgrade_fixture "SELECT to_regclass('public.marker') IS NULL" t
# Only the isolated harness resets its own fixture, never the recipe.
sql "$target_id" postgres 'DROP DATABASE upgrade_fixture'
echo 'PASS: existing target is rejected without overwriting its sentinel'

run_recipe postgres 'source pass' 17 --restore
expect "$target_id" upgrade_fixture "SELECT id || ':' || payload FROM marker" 1:synthetic
expect "$target_id" upgrade_fixture "SELECT encode(lo_get(43210),'hex')" 00c0ffee
expect "$target_id" upgrade_fixture "SELECT pg_get_serial_sequence('marker', 'id')" public.marker_id_seq
expect "$target_id" upgrade_fixture "INSERT INTO marker (payload) VALUES ('after') RETURNING id" 42
expect "$target_id" upgrade_fixture 'SELECT count(*) FROM pg_publication' 0
expect "$target_id" upgrade_fixture 'SELECT count(*) FROM pg_subscription' 0
reject 'repeat restore' 'target database already exists' postgres 'source pass' 17 --restore
expect "$target_id" upgrade_fixture 'SELECT count(*) FROM marker' 2
echo 'PASS: explicit restore preserves row, identity state/ownership and large object; no publication/subscription; retry refused'

sql "$target_id" postgres 'DROP DATABASE upgrade_fixture'
sql "$source_id" postgres 'CREATE ROLE source_only'
sql "$source_id" upgrade_fixture 'CREATE POLICY fixture_policy ON marker TO source_only USING (true)'
reject 'partial restore' 'role "source_only" does not exist' postgres 'source pass' 17 --restore
[[ $rejection_output == *'target may be partial; do not retry'* ]] || fail 'partial restore warning missing'
expect "$target_id" upgrade_fixture 'SELECT payload FROM marker WHERE id=1' synthetic
expect "$target_id" upgrade_fixture "SELECT count(*) FROM pg_policies WHERE policyname='fixture_policy'" 0
reject 'retry of partial restore' 'target database already exists' postgres 'source pass' 17 --restore
expect "$target_id" upgrade_fixture 'SELECT count(*) FROM marker' 1
echo 'PASS: real late restore failure leaves partial target and retry refuses it'

# Keep the namespace alive after the non-PID-1 recipe exits. TERM to the
# recipe PID alone must stop its own real client, not the container.
client_exec() { docker_local exec "$client_id" bash -ec "$@"; }
wait_sql() {
  local end=$((SECONDS+15)) actual
  while :; do
    actual=$(sql "$1" "$2" "$3") || fail 'readiness query failed'
    [[ $actual != "$4" ]] || return 0
    (( SECONDS < end )) || fail 'fixture did not reach the expected SQL state'
    sleep 0.1
  done
}
cancel_client() {
  local program=$1 server=$2 active=$3 gate=${4:-}
  local child i live=gone rc scratch still_active
  client_id=$(client_docker postgres 'source pass' 17 -d '
    export TMPDIR=/tmp/recipe-scratch
    mkdir "$TMPDIR"
    bash "$@" >/tmp/recipe.log 2>&1 &
    pid=$!
    echo "$pid" >/tmp/recipe.pid
    wait "$pid"
    echo "$?" >/tmp/recipe.status
    exec sleep 45
  ' --restore)
  wait_sql "$server" postgres "$active" t
  child=$(client_exec '
    read -r p </tmp/recipe.pid
    [[ $p != 1 ]]
    for c in $(</proc/$p/task/$p/children); do
      if [[ $(</proc/$c/comm) == "$1" ]]; then
        kill -TERM "$p"
        echo "$c"
        exit 0
      fi
    done
    exit 1
  ' bash "$program") || fail "could not locate active real $program"
  for (( i=0; i<15; i++ )); do
    if ! client_exec '[[ -d /proc/$1 ]]' bash "$child"; then break; fi
    sleep 0.1
  done
  if client_exec '[[ -d /proc/$1 ]]' bash "$child"; then live=alive; fi
  # The server may still finish the in-flight SQL. No further TOC work may start.
  still_active=$(sql "$server" postgres "$active")
  printf 'TERM %s: client PID %s %s; SQL still active=%s\n' "$program" "$child" "$live" "$still_active"
  if [[ -n $gate ]]; then expect "$server" postgres "$gate" t; fi
  if [[ $live == alive ]]; then wait_sql "$server" postgres "$active" f; fi
  for (( i=0; i<30; i++ )); do
    if client_exec '[[ -f /tmp/recipe.status ]]'; then break; fi
    sleep 0.1
  done
  rc=$(client_exec 'read -r status </tmp/recipe.status; echo "$status"') || fail 'recipe did not exit'
  scratch=$(client_exec 'shopt -s nullglob dotglob; files=(/tmp/recipe-scratch/*); echo "${#files[@]}"')
  printf 'TERM %s: recipe exit=%s; scratch entries=%s\n' "$program" "$rc" "$scratch"
  [[ $rc == 143 && $scratch == 0 ]] || fail 'TERM did not exit 143 with empty scratch'
  wait_sql "$server" postgres "$active" f
  cancelled_client=$live
}

sql "$target_id" postgres 'DROP DATABASE upgrade_fixture'
sql "$source_id" upgrade_fixture "
  DROP POLICY fixture_policy ON marker;
  CREATE FUNCTION held_index_key(bigint) RETURNS bigint LANGUAGE plpgsql IMMUTABLE AS \$\$
  BEGIN
    IF current_setting('server_version_num')::int >= 180000 THEN
      PERFORM pg_sleep(8);
    END IF;
    RETURN \$1;
  END \$\$;
  CREATE INDEX held_index ON marker (held_index_key(id));
  CREATE POLICY late_policy ON marker USING (true);
"
restore_active="SELECT EXISTS (SELECT FROM pg_stat_activity WHERE application_name='pg_restore' AND wait_event='PgSleep' AND query LIKE 'CREATE INDEX held_index%')"
cancel_client pg_restore "$target_id" "$restore_active"
client_exec '[[ $(</tmp/recipe.log) == *"target may be partial; do not retry"* ]]' || fail 'cancellation partial-target warning missing'
expect "$target_id" upgrade_fixture 'SELECT payload FROM marker WHERE id=1' synthetic
late=$(sql "$target_id" upgrade_fixture "SELECT count(*) FROM pg_policies WHERE policyname='late_policy'")
printf 'TERM pg_restore: policies later than the in-flight index=%s\n' "$late"
reject 'retry of cancelled restore' 'target database already exists' postgres 'source pass' 17 --restore
echo 'PASS: retry of cancelled restore refused the existing database'
restore_cancel=$cancelled_client
docker_local rm -fv "$client_id" >/dev/null
client_id=

sql "$target_id" postgres 'DROP DATABASE upgrade_fixture'
sql "$source_id" upgrade_fixture 'BEGIN; LOCK TABLE marker IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(8); COMMIT' >/dev/null &
lock_pid=$!
dump_gate="SELECT EXISTS (SELECT FROM pg_stat_activity WHERE wait_event='PgSleep' AND query LIKE 'BEGIN; LOCK TABLE marker%')"
wait_sql "$source_id" postgres "$dump_gate" t
dump_active="SELECT EXISTS (SELECT FROM pg_stat_activity WHERE application_name='pg_dump' AND wait_event_type='Lock')"
cancel_client pg_dump "$source_id" "$dump_active" "$dump_gate"
wait "$lock_pid"
absent
[[ $restore_cancel == gone && $late == 0 ]] || fail 'restore client survived TERM or performed late writes'
echo 'PASS: TERM to recipe PID stopped real pg_restore before later writes, cleared scratch, and warned of partial state'
[[ $cancelled_client == gone ]] || fail 'dump client survived TERM'
echo 'PASS: TERM to recipe PID stopped real pg_dump, cleared scratch, and did not create target'
