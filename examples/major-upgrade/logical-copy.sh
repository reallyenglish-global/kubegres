#!/usr/bin/env bash
# Bounded single-database reference. Not a general-purpose production cutover.
# Trusted operators must qualify backup, DDL exclusion, writer inventory, TLS,
# isolated destination and hook image/credential files before approving a run.
set -euo pipefail
export PGSERVICEFILE=${PGSERVICEFILE:-/credentials/pg_service.conf}
# Trusted operator-provided shell settings, never fetched from workload env.
source "${ONLINE_CONFIG:-/credentials/online.env}"
: "${KUBEGRES_RUN_ID:?}" "${KUBEGRES_PLAN_DIGEST:?}" "${SOURCE_SYSTEM_ID:?}" "${TARGET_SYSTEM_ID:?}" "${WRITER_ROLE:?}"
: "${SOURCE_MAJOR:?}" "${TARGET_MAJOR:?}" "${TIMEOUT_SECONDS:=60}" "${MAX_LAG_BYTES:=16777216}"
[[ $SOURCE_SYSTEM_ID =~ ^[0-9]+$ && $TARGET_SYSTEM_ID =~ ^[0-9]+$ && $WRITER_ROLE =~ ^[a-z_][a-z_0-9]*$ && $TIMEOUT_SECONDS =~ ^[0-9]+$ && $MAX_LAG_BYTES =~ ^[0-9]+$ ]] || exit 2
fail() { printf 'STOP: %s; no automatic retry or rollback\n' "$*" >&2; exit 1; }
sql() { local service=$1 query=$2; shift 2; psql -XqAt -v ON_ERROR_STOP=1 -v run="$KUBEGRES_RUN_ID" -v digest="$KUBEGRES_PLAN_DIGEST" "service=$service connect_timeout=5" "$@" <<< "$query"; }
expect() { [[ $(sql "$1" "$2") == "$3" ]] || fail "$4"; }
identity() {
 expect source "SELECT system_identifier::text FROM pg_control_system()" "$SOURCE_SYSTEM_ID" 'publisher identity changed'
 expect target "SELECT system_identifier::text FROM pg_control_system()" "$TARGET_SYSTEM_ID" 'target identity changed'
 expect source "SELECT current_setting('server_version_num')::int / 10000" "$SOURCE_MAJOR" 'wrong source major'
 expect target "SELECT current_setting('server_version_num')::int / 10000" "$TARGET_MAJOR" 'wrong target major'
 [[ $TARGET_MAJOR -gt $SOURCE_MAJOR && $SOURCE_SYSTEM_ID != "$TARGET_SYSTEM_ID" ]] || fail 'independent newer target required'
 expect source 'SELECT pg_is_in_recovery()' f 'publisher must be direct primary'
 expect target 'SELECT pg_is_in_recovery()' f 'target must be direct primary'
}
inventory() {
 expect source "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relname !~ '^[a-z_][a-z_0-9]*$'" 0 'noncanonical relation names unsupported'
 expect source "SELECT count(*) FROM pg_roles WHERE rolcanlogin AND rolname NOT IN ('postgres','$WRITER_ROLE')" 0 'additional login roles require a separately qualified fence'
 expect source "SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='public'" 0 'custom functions unsupported'
 expect source "SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal" 0 'custom triggers unsupported'
 expect source "SELECT count(*) FROM pg_class WHERE relrowsecurity" 0 'row security unsupported'
 expect source "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%' AND (n.nspname<>'public' OR c.relkind NOT IN ('r','i','S','t') OR c.relpersistence<>'p' OR (c.relkind='r' AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid=c.oid AND i.indisprimary)))" 0 'unsupported relation/schema or missing primary key'
 expect source 'SELECT count(*) FROM pg_largeobject_metadata' 0 'large objects are not logically replicated'
 expect source "SELECT count(*) FROM pg_extension WHERE extname<>'plpgsql'" 0 'extensions require a separate qualified recipe'
 expect source "SELECT count(*) FROM pg_roles WHERE rolname='$WRITER_ROLE' AND NOT rolsuper AND NOT rolcreaterole AND NOT rolcreatedb AND NOT rolreplication AND NOT rolbypassrls" 1 'writer must be an unprivileged dedicated role'
 expect source "SELECT count(*) FROM pg_auth_members m JOIN pg_roles r ON r.oid=m.member WHERE r.rolname='$WRITER_ROLE'" 0 'writer membership unsupported'
 expect source "SELECT count(*) FROM pg_class WHERE relowner=(SELECT oid FROM pg_roles WHERE rolname='$WRITER_ROLE')" 0 'writer must not own schema objects'
 expect source "SELECT has_schema_privilege('$WRITER_ROLE','public','CREATE')" f 'writer DDL privileges unsupported'
 expect source "SELECT count(*) FROM pg_prepared_xacts" 0 'prepared transactions unsupported'
}
schema_digest() {
 sql source "SELECT md5(COALESCE(string_agg(definition,E'\\n' ORDER BY definition),'')) FROM (SELECT format('%I.%I:%s:%I:%s:%s:%s:%s',n.nspname,c.relname,a.attnum,a.attname,format_type(a.atttypid,a.atttypmod),a.attnotnull,a.attidentity,COALESCE(pg_get_expr(d.adbin,d.adrelid),'')) AS definition FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_attribute a ON a.attrelid=c.oid LEFT JOIN pg_attrdef d ON d.adrelid=c.oid AND d.adnum=a.attnum WHERE n.nspname='public' AND c.relkind='r' AND a.attnum>0 AND NOT a.attisdropped UNION ALL SELECT pg_get_indexdef(i.indexrelid) FROM pg_index i JOIN pg_class c ON c.oid=i.indrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public') definitions"
}
bound() {
 expect target "SELECT schema_digest FROM kubegres_upgrade.journal WHERE run=:'run'" "$(schema_digest)" 'source schema changed after bootstrap'
 expect target "SELECT count(*) FROM kubegres_upgrade.journal WHERE run=:'run' AND digest=:'digest' AND source_id='$SOURCE_SYSTEM_ID' AND target_id='$TARGET_SYSTEM_ID'" 1 'run identity mismatch'
}
health() {
 expect source "SELECT count(*) FROM pg_replication_slots WHERE slot_name='kubegres_upgrade_sub' AND slot_type='logical' AND database=current_database() AND active AND wal_status IN ('reserved','extended') AND invalidation_reason IS NULL AND pg_wal_lsn_diff(pg_current_wal_lsn(),restart_lsn)<=$MAX_LAG_BYTES" 1 'slot missing, inactive, invalidated or WAL budget exceeded'
 expect target "SELECT count(*) FROM pg_subscription WHERE subname='kubegres_upgrade_sub' AND subenabled" 1 'subscription disabled'
 expect target "SELECT count(*) FROM pg_stat_subscription WHERE subname='kubegres_upgrade_sub' AND worker_type='apply' AND pid IS NOT NULL" 1 'apply worker absent'
}
ready_tables() {
 expect target "SELECT count(*)>0 AND bool_and(srsubstate='r') FROM pg_subscription_rel" t 'initial table synchronization incomplete'
}
wait_query() { local until=$((SECONDS+TIMEOUT_SECONDS)); while [[ $(sql "$1" "$2") != "$3" ]]; do ((SECONDS<until)) || fail "$4"; sleep .2; done; }
identity
case ${1:?step required} in
 preflight)
  inventory
  expect source 'SELECT count(*) FROM pg_publication' 0 'existing publication unsupported'
  expect source 'SELECT count(*) FROM pg_subscription' 0 'existing subscription unsupported'
  expect target "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%'" 0 'nonempty target refused'
  expect target 'SELECT count(*) FROM pg_subscription' 0 'target subscription already exists'
  ;;
 bootstrap)
  # Repeat preflight immediately before first mutation; no restore over partial DB.
  bash "$0" preflight
  sql target "CREATE SCHEMA kubegres_upgrade; CREATE TABLE kubegres_upgrade.journal(run text PRIMARY KEY,digest text,source_id text,target_id text,phase text,watermark pg_lsn,schema_digest text); INSERT INTO kubegres_upgrade.journal VALUES (:'run',:'digest','$SOURCE_SYSTEM_ID','$TARGET_SYSTEM_ID','bootstrap',NULL,NULL);"
  pg_dump 'service=source' --schema-only --no-owner --no-privileges | psql -Xq -v ON_ERROR_STOP=1 'service=target'
  sql source 'CREATE TABLE public.kubegres_upgrade_barrier(token text PRIMARY KEY, watermark pg_lsn NOT NULL)'
  sql target 'CREATE TABLE public.kubegres_upgrade_barrier(token text PRIMARY KEY, watermark pg_lsn NOT NULL)'
  sql target "UPDATE kubegres_upgrade.journal SET schema_digest=:'schema' WHERE run=:'run'" -v schema="$(schema_digest)"
  ;;
 copy)
  bound; inventory
  expect target "SELECT phase FROM kubegres_upgrade.journal WHERE run=:'run'" bootstrap 'copy replay refused'
  sql target "UPDATE kubegres_upgrade.journal SET phase='copy-claimed' WHERE run=:'run'"
  tables=$(sql source "SELECT string_agg(format('%I.%I',n.nspname,c.relname),',' ORDER BY c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind='r'")
  sql source "CREATE PUBLICATION kubegres_upgrade_pub FOR TABLE $tables"
  # conninfo is an explicitly supplied credential file, not copied from workloads.
  conn=$(< /credentials/replication-conninfo)
  sql target "CREATE SUBSCRIPTION kubegres_upgrade_sub CONNECTION :'conn' PUBLICATION kubegres_upgrade_pub WITH (copy_data=true)" -v conn="$conn"
  unset conn
  wait_query target "SELECT count(*)>0 AND bool_and(srsubstate='r') FROM pg_subscription_rel" t 'initial copy deadline exceeded'
  health
  sql target "UPDATE kubegres_upgrade.journal SET phase='copied' WHERE run=:'run'"
  ;;
 check)
  bound; inventory; health; ready_tables
  ;;
 validate)
  bound; inventory; health; ready_tables
  expect target "SELECT phase FROM kubegres_upgrade.journal WHERE run=:'run'" copied 'validation replay refused'
  # Approval for this phase permits downtime. The narrow reference supports only
  # this dedicated non-owning app role; superuser/admin/background writes must
  # already be excluded by deployment policy. A Service switch is not a fence.
  sql target "UPDATE kubegres_upgrade.journal SET phase='freeze-claimed' WHERE run=:'run'"
  sql source "ALTER ROLE $WRITER_ROLE NOLOGIN; SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename='$WRITER_ROLE' AND pid<>pg_backend_pid();"
  expect source "SELECT count(*) FROM pg_stat_activity WHERE usename='$WRITER_ROLE'" 0 'existing writer sessions remain'
  identity; health; ready_tables
  # The frozen source watermark precedes the barrier commit. Observing this
  # barrier AND the subscription origin proves all earlier commits were applied.
  watermark=$(sql source 'SELECT pg_current_wal_insert_lsn()')
  sql source "INSERT INTO kubegres_upgrade_barrier VALUES (:'run',:'watermark')" -v watermark="$watermark"
  wait_query target "SELECT count(*) FROM kubegres_upgrade_barrier WHERE token=:'run' AND watermark='$watermark'::pg_lsn" 1 'final frozen barrier not applied'
  # Obtain the applied barrier value from the target, not a moving source LSN.
  applied=$(sql target "SELECT watermark FROM kubegres_upgrade_barrier WHERE token=:'run'")
  [[ $applied == "$watermark" ]] || fail 'final watermark mismatch'
  wait_query target "SELECT count(*) FROM pg_replication_origin_status o JOIN pg_subscription s ON o.external_id='pg_'||s.oid::text WHERE s.subname='kubegres_upgrade_sub' AND o.remote_lsn>='$watermark'::pg_lsn" 1 'origin did not reach frozen watermark'
  # Sequence state is not logically replicated. Preserve is_called as well.
  sequences=$(sql source "SELECT format('%I.%I',n.nspname,c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind='S' AND n.nspname='public' ORDER BY c.oid")
  while IFS='|' read -r name; do
   [[ -n $name ]] || continue
   state=$(sql source "SELECT last_value,is_called FROM $name")
   IFS='|' read -r value called <<< "$state"
   sql target "SELECT setval(:'seq'::regclass,$value,'$called'::boolean)" -v seq="$name" >/dev/null
  done <<< "$sequences"
  relations=$(sql source "SELECT format('%I.%I',n.nspname,c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind='r' AND n.nspname='public' ORDER BY c.oid")
  while read -r name; do
   [[ -n $name ]] || continue
   query="COPY (SELECT row_to_json(t)::text AS row FROM $name t ORDER BY row_to_json(t)::text COLLATE \"C\") TO STDOUT"
   source_hash=$(sql source "$query" | sha256sum)
   target_hash=$(sql target "$query" | sha256sum)
   [[ $source_hash == "$target_hash" ]] || fail 'frozen table contents differ'
  done <<< "$relations"
  identity; health
  sql target "UPDATE kubegres_upgrade.journal SET phase='validated',watermark=:'watermark' WHERE run=:'run'" -v watermark="$watermark"
  ;;
 *) fail 'unsupported phase; cutover and cleanup are deliberately not implemented';;
esac
printf 'verified %s\n' "$1"
