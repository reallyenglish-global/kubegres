#!/usr/bin/env bash
# Synthetic test-only controls, never included in an operational hook image.
set -euo pipefail
export PGSERVICEFILE=/credentials/pg_service.conf
sql() { psql -XqAt -v ON_ERROR_STOP=1 "service=$1" -c "$2"; }
case $1 in
 begin-copy)
  # Block the first COPY statement *inside* the table-sync worker, after its
  # publisher snapshot has been established. New writes must then arrive in WAL,
  # not merely be included in an initial snapshot taken after the fixture write.
  sql target 'CREATE FUNCTION kubegres_upgrade.fixture_copy_gate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock(101); RETURN NULL; END $$; CREATE TRIGGER fixture_copy_gate BEFORE INSERT ON items FOR EACH STATEMENT EXECUTE FUNCTION kubegres_upgrade.fixture_copy_gate(); ALTER TABLE items ENABLE ALWAYS TRIGGER fixture_copy_gate;'
  psql -XqAt -v ON_ERROR_STOP=1 service=target -c 'SELECT pg_advisory_lock(101); SELECT pg_sleep(15);' >/copy-lock.log 2>&1 &
  for i in {1..100}; do [[ $(sql target "SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND objid=101 AND granted") == 1 ]] && break; sleep .05; done
  [[ $(sql target "SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND objid=101 AND granted") == 1 ]]
  touch /copy-lock-ready
  for i in {1..100}; do
   if [[ $(sql target "SELECT count(*) FROM pg_stat_subscription s JOIN pg_stat_activity a ON a.pid=s.pid WHERE s.relid='items'::regclass AND a.wait_event='advisory'") == 1 ]]; then
    [[ $(sql target "SELECT count(*) FROM pg_subscription_rel WHERE srsubstate<>'r'") != 0 ]]
    sql source "SET ROLE fixture_writer; INSERT INTO items(payload) SELECT 'during-copy' FROM generate_series(1,200); UPDATE items SET payload='updated-during-copy' WHERE id=1; DELETE FROM items WHERE id=2;"
    touch /concurrent-write-proven
    exit 0
   fi
   sleep .1
  done
  exit 1;;
 block-barrier)
  psql -XqAt -v ON_ERROR_STOP=1 service=target -c 'BEGIN; LOCK kubegres_upgrade_barrier IN SHARE MODE; SELECT pg_sleep(90); COMMIT;' >/barrier-lock.log 2>&1 &
  for i in {1..100}; do
   if [[ $(sql target "SELECT count(*) FROM pg_locks WHERE relation='kubegres_upgrade_barrier'::regclass AND mode='ShareLock' AND granted") == 1 ]]; then touch /barrier-lock-ready; wait; exit 0; fi
   sleep .05
  done
  exit 1;;
 lag)
  sql target 'DROP TRIGGER fixture_copy_gate ON items; DROP FUNCTION kubegres_upgrade.fixture_copy_gate()'
  sql source 'ALTER TABLE items ADD COLUMN drift_probe text'
  if bash /logical-copy.sh check >/ddl-negative.log 2>&1; then echo 'DDL drift accepted' >&2; exit 1; fi
  [[ $(</ddl-negative.log) == *'source schema changed after bootstrap'* ]]
  sql source 'ALTER TABLE items DROP COLUMN drift_probe'
  cp /credentials/online.env /budget.env
  printf '\nMAX_LAG_BYTES=0\n' >> /budget.env
  if ONLINE_CONFIG=/budget.env bash /logical-copy.sh check >/budget-negative.log 2>&1; then echo 'WAL budget exhaustion accepted' >&2; exit 1; fi
  [[ $(</budget-negative.log) == *'WAL budget exceeded'* ]]
  sql target 'ALTER SUBSCRIPTION kubegres_upgrade_sub DISABLE'
  # The real hook must reject an absent barrier / stopped receiver, not just
  # eventually time out on an unrelated query.
  if bash /logical-copy.sh check >/lag-negative.log 2>&1; then exit 1; fi
  sql target 'ALTER SUBSCRIPTION kubegres_upgrade_sub ENABLE'
  for i in {1..100}; do bash /logical-copy.sh check >/resume-check.log 2>&1 && break; sleep .1; done
  bash /logical-copy.sh check >/resume-check.log 2>&1
  psql -XqAt -v ON_ERROR_STOP=1 'service=source user=fixture_writer' -c 'SELECT pg_sleep(90)' >/existing-writer.log 2>&1 &
  for i in {1..100}; do [[ $(sql source "SELECT count(*) FROM pg_stat_activity WHERE usename='fixture_writer'") == 1 ]] && break; sleep .05; done
  [[ $(sql source "SELECT count(*) FROM pg_stat_activity WHERE usename='fixture_writer'") == 1 ]]
  ;;
 check)
  read -r KUBEGRES_RUN_ID KUBEGRES_PLAN_DIGEST < /run-binding
  export KUBEGRES_RUN_ID KUBEGRES_PLAN_DIGEST
  exec bash /logical-copy.sh check;;
 *) exit 2;;
esac
